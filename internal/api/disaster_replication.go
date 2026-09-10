package api

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/xiaoyannzbbb/procmesh/internal/auth"
	"github.com/xiaoyannzbbb/procmesh/internal/backup"
	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/errcode"
	"github.com/xiaoyannzbbb/procmesh/internal/freshness"
	"github.com/xiaoyannzbbb/procmesh/internal/process"
	"github.com/xiaoyannzbbb/procmesh/internal/rpc"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
	procmeshv1 "github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1"
	"github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1/procmeshv1connect"
	"golang.org/x/sync/errgroup"
)

var _ procmeshv1connect.DisasterReplicationServiceHandler = (*DisasterReplicationAPI)(nil)

type DisasterReplicationForwarder interface {
	DisasterReplication(context.Context, Route) (procmeshv1connect.DisasterReplicationServiceClient, error)
}

type PeerReplicationForwarder interface {
	PeerReplication(context.Context, Route) (procmeshv1connect.PeerReplicationServiceClient, error)
}

// DisasterReplicationAPI implements DisasterReplicationService for disaster recovery replication.
type DisasterReplicationAPI struct {
	ClusterID      string
	ClusterIDFn    func() string
	NodeID         string
	LocalID        string
	Auth           *auth.Service
	Store          *store.Store
	StateFn        func() control.State
	ApplyFn        func(control.Command, time.Duration) error
	IsLeader       func() bool
	LeaderTerm     func() uint64
	LeaderAddr     func() string
	LeaderRoute    func() (Route, bool)
	Forward        any
	Router         *Router
	LocalOnly      bool
	Now            func() time.Time
	Backup         *backup.Engine
	PeerStore      *backup.PeerStore
	SnapshotLister interface {
		ListLocal(context.Context) ([]backup.Meta, error)
	}
	Members     func() []cluster.NodeSummary
	DispatchRun func(backup.FrozenReplicationRun)

	inventoryMu    sync.Mutex
	inventoryCache map[string]cachedReplicaInventory
}

type cachedReplicaInventory struct {
	snapshots   []*procmeshv1.ReplicaSnapshot
	lastUpdated int64
}

const recoverableSnapshotHopTimeout = 2 * time.Second

// GetTopology returns the cluster topology for replication planning.
func (d *DisasterReplicationAPI) GetTopology(ctx context.Context, req *connect.Request[procmeshv1.GetTopologyRequest]) (*connect.Response[procmeshv1.GetTopologyResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	if d.Members == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "cluster membership unavailable"))
	}

	nodes := d.replicationTopology()
	topologyNodes := make([]*procmeshv1.AgentTopologyNode, 0, len(nodes))

	for _, n := range nodes {
		topologyNodes = append(topologyNodes, &procmeshv1.AgentTopologyNode{
			NodeId:         n.NodeID,
			Hostname:       n.Hostname,
			Host:           n.Host,
			Rack:           n.Rack,
			Zone:           n.Zone,
			CapacityWeight: n.CapacityWeight,
			Admitted:       n.Admitted,
			Alive:          n.Alive,
		})
	}

	return connect.NewResponse(&procmeshv1.GetTopologyResponse{
		Nodes:     topologyNodes,
		ClusterId: d.clusterID(),
	}), nil
}

// GeneratePolicyDraft generates a policy draft without writing to Raft.
// Returns routes, warnings, inbound load, and topology health.
func (d *DisasterReplicationAPI) GeneratePolicyDraft(ctx context.Context, req *connect.Request[procmeshv1.GeneratePolicyDraftRequest]) (*connect.Response[procmeshv1.GeneratePolicyDraftResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, false, true); err != nil {
		return nil, err
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.GeneratePolicyDraft(ctx, req)
	}

	rec := controlMutation{Action: "replication.draft.generate", Resource: "replication_draft:" + req.Msg.Name, PolicyID: req.Msg.Name}
	if d.Members == nil {
		d.audit(ctx, rec, errcode.E(errcode.UNAVAILABLE, "cluster membership unavailable"))
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "cluster membership unavailable"))
	}

	topologyNodes := d.replicationTopology()
	draftRevision := topologyDraftRevision(topologyNodes)
	sources, err := d.state().ResolveReplicationSources(req.Msg.SourceSelector, req.Msg.SourceIds)
	if err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	// Generate routes
	result, err := backup.GenerateRoutesForSources(topologyNodes, sources, int(req.Msg.ReplicaFactor), backup.TopologyConstraints{})
	if err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	// Convert routes
	routes := make([]*procmeshv1.ReplicationRoute, 0, len(result.Routes))
	inboundLoad := make(map[string]int32)
	for _, r := range result.Routes {
		routes = append(routes, &procmeshv1.ReplicationRoute{
			SourceNodeId:  r.SourceNodeID,
			TargetNodeIds: r.TargetNodeIDs,
			Warnings:      r.Warnings,
		})
		for _, target := range r.TargetNodeIDs {
			inboundLoad[target]++
		}
	}

	// Compute topology health
	topologyHealth := "HEALTHY"
	if len(result.Warnings) > 0 {
		topologyHealth = "DEGRADED"
	}

	// Compute draft hash
	draftHash := computePolicyDraftHashForTopology(req.Msg, draftRevision)

	draft := &procmeshv1.PolicyDraft{
		Name:                req.Msg.Name,
		Enabled:             req.Msg.Enabled,
		SourceSelector:      req.Msg.SourceSelector,
		SourceIds:           req.Msg.SourceIds,
		ReplicaFactor:       req.Msg.ReplicaFactor,
		Routes:              routes,
		Trigger:             req.Msg.Trigger,
		PrimaryPolicyIds:    req.Msg.PrimaryPolicyIds,
		ScheduleCron:        req.Msg.ScheduleCron,
		Timezone:            req.Msg.Timezone,
		RetentionKeepLast:   req.Msg.RetentionKeepLast,
		RetentionKeepDays:   req.Msg.RetentionKeepDays,
		RetentionMaxBytes:   req.Msg.RetentionMaxBytes,
		MaxConcurrency:      req.Msg.MaxConcurrency,
		VerifyAfterCopy:     req.Msg.VerifyAfterCopy,
		BandwidthLimit:      req.Msg.BandwidthLimit,
		TopologyConstraints: req.Msg.TopologyConstraints,
		DraftRevision:       draftRevision,
		DraftHash:           draftHash,
		GlobalWarnings:      result.Warnings,
		InboundLoad:         inboundLoad,
		TopologyHealth:      topologyHealth,
	}

	d.audit(ctx, rec, nil)
	return connect.NewResponse(&procmeshv1.GeneratePolicyDraftResponse{
		Draft: draft,
	}), nil
}

// ApplyPolicyDraft applies a policy draft to Raft with CAS semantics.
func (d *DisasterReplicationAPI) ApplyPolicyDraft(ctx context.Context, req *connect.Request[procmeshv1.ApplyPolicyDraftRequest]) (*connect.Response[procmeshv1.ApplyPolicyDraftResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	if req.Msg.Meta == nil || req.Msg.Meta.OperationId == "" {
		return nil, ToConnect(errcode.E(errcode.INVALID, "operation_id required"))
	}

	if req.Msg.Draft == nil {
		return nil, ToConnect(errcode.E(errcode.INVALID, "draft required"))
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.ApplyPolicyDraft(ctx, req)
	}
	if d.ApplyFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}

	if req.Msg.DraftRevision == 0 || req.Msg.DraftRevision != req.Msg.Draft.DraftRevision || req.Msg.DraftHash == "" || req.Msg.DraftHash != req.Msg.Draft.DraftHash {
		return nil, ToConnect(errcode.E(errcode.CONFLICT, "draft revision or hash mismatch"))
	}
	topologyNodes := d.replicationTopology()
	currentRevision := topologyDraftRevision(topologyNodes)
	if req.Msg.DraftRevision != currentRevision {
		return nil, ToConnect(errcode.E(errcode.CONFLICT, "topology changed since preview"))
	}
	sources, err := d.state().ResolveReplicationSources(req.Msg.Draft.SourceSelector, req.Msg.Draft.SourceIds)
	if err != nil {
		return nil, ToConnect(err)
	}
	generated, err := backup.GenerateRoutesForSources(topologyNodes, sources, int(req.Msg.Draft.ReplicaFactor), backup.TopologyConstraints{})
	if err != nil {
		return nil, ToConnect(err)
	}
	serverRoutes := make([]*procmeshv1.ReplicationRoute, 0, len(generated.Routes))
	for _, route := range generated.Routes {
		serverRoutes = append(serverRoutes, &procmeshv1.ReplicationRoute{SourceNodeId: route.SourceNodeID, TargetNodeIds: route.TargetNodeIDs, Warnings: route.Warnings})
	}
	draftRequest := &procmeshv1.GeneratePolicyDraftRequest{
		Name:                req.Msg.Draft.Name,
		Enabled:             req.Msg.Draft.Enabled,
		SourceSelector:      req.Msg.Draft.SourceSelector,
		SourceIds:           req.Msg.Draft.SourceIds,
		ReplicaFactor:       req.Msg.Draft.ReplicaFactor,
		Trigger:             req.Msg.Draft.Trigger,
		PrimaryPolicyIds:    req.Msg.Draft.PrimaryPolicyIds,
		ScheduleCron:        req.Msg.Draft.ScheduleCron,
		Timezone:            req.Msg.Draft.Timezone,
		RetentionKeepLast:   req.Msg.Draft.RetentionKeepLast,
		RetentionKeepDays:   req.Msg.Draft.RetentionKeepDays,
		RetentionMaxBytes:   req.Msg.Draft.RetentionMaxBytes,
		MaxConcurrency:      req.Msg.Draft.MaxConcurrency,
		VerifyAfterCopy:     req.Msg.Draft.VerifyAfterCopy,
		BandwidthLimit:      req.Msg.Draft.BandwidthLimit,
		TopologyConstraints: req.Msg.Draft.TopologyConstraints,
	}
	expectedHash := computePolicyDraftHashForTopology(draftRequest, currentRevision)
	legacyHashMatches := computeLegacyDraftHashForTopology(draftRequest, serverRoutes, currentRevision) == req.Msg.DraftHash
	if expectedHash != req.Msg.DraftHash && !legacyHashMatches {
		legacyGenerated, legacyErr := backup.GenerateRoutesForSourcesPreRing(topologyNodes, sources, int(req.Msg.Draft.ReplicaFactor), backup.TopologyConstraints{})
		if legacyErr == nil {
			legacyRoutes := make([]*procmeshv1.ReplicationRoute, 0, len(legacyGenerated.Routes))
			for _, route := range legacyGenerated.Routes {
				legacyRoutes = append(legacyRoutes, &procmeshv1.ReplicationRoute{SourceNodeId: route.SourceNodeID, TargetNodeIds: route.TargetNodeIDs, Warnings: route.Warnings})
			}
			legacyHashMatches = computeLegacyDraftHashForTopology(draftRequest, legacyRoutes, currentRevision) == req.Msg.DraftHash
		}
	}
	if expectedHash != req.Msg.DraftHash && !legacyHashMatches {
		return nil, ToConnect(errcode.E(errcode.CONFLICT, "draft hash mismatch"))
	}

	// Convert routes
	routes := make([]control.ReplicationRoute, 0, len(req.Msg.Draft.Routes))
	for _, r := range req.Msg.Draft.Routes {
		routes = append(routes, control.ReplicationRoute{
			SourceNodeID:  r.SourceNodeId,
			TargetNodeIDs: r.TargetNodeIds,
		})
	}

	// Convert topology constraints
	constraints := make(map[string]string)
	for k, v := range req.Msg.Draft.TopologyConstraints {
		constraints[k] = v
	}

	body := control.ReplicationPolicyPutBody{
		OperationID:           req.Msg.Meta.OperationId,
		PolicyID:              req.Msg.PolicyId,
		Name:                  req.Msg.Draft.Name,
		Enabled:               req.Msg.Draft.Enabled,
		SourceSelector:        req.Msg.Draft.SourceSelector,
		SourceIDs:             req.Msg.Draft.SourceIds,
		ReplicaFactor:         int(req.Msg.Draft.ReplicaFactor),
		Routes:                routes,
		Trigger:               req.Msg.Draft.Trigger,
		PrimaryPolicyIDs:      req.Msg.Draft.PrimaryPolicyIds,
		ScheduleCron:          req.Msg.Draft.ScheduleCron,
		Timezone:              req.Msg.Draft.Timezone,
		RetentionKeepLast:     int(req.Msg.Draft.RetentionKeepLast),
		RetentionKeepDays:     int(req.Msg.Draft.RetentionKeepDays),
		RetentionMaxBytes:     req.Msg.Draft.RetentionMaxBytes,
		MaxConcurrency:        int(req.Msg.Draft.MaxConcurrency),
		VerifyAfterCopy:       req.Msg.Draft.VerifyAfterCopy,
		BandwidthLimit:        req.Msg.Draft.BandwidthLimit,
		TopologyConstraints:   constraints,
		RouteTopologyRevision: currentRevision,
		ExpectedRevision:      req.Msg.ExpectedRevision,
	}

	cmd, err := control.EncodeCommand(control.CmdReplicationPolicyPut, body)
	if err != nil {
		return nil, ToConnect(err)
	}

	rec := controlMutation{Action: "replication.draft.apply", Resource: "replication_policy:" + req.Msg.PolicyId, OperationID: req.Msg.Meta.OperationId, PolicyID: req.Msg.PolicyId}
	if err := d.ApplyFn(cmd, 5*time.Second); err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	// Read back the policy to get the revision
	st := d.StateFn()
	policy, ok := st.ReplicationPolicies[req.Msg.PolicyId]
	if !ok {
		d.audit(ctx, rec, errcode.E(errcode.NOT_FOUND, "policy not found after apply"))
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "policy not found after apply"))
	}

	d.audit(ctx, rec, nil)
	return connect.NewResponse(&procmeshv1.ApplyPolicyDraftResponse{
		PolicyId: req.Msg.PolicyId,
		Revision: policy.Revision,
	}), nil
}

// ListPolicies lists all replication policies.
func (d *DisasterReplicationAPI) ListPolicies(ctx context.Context, req *connect.Request[procmeshv1.ListPoliciesRequest]) (*connect.Response[procmeshv1.ListPoliciesResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	if d.StateFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}

	st := d.StateFn()
	currentTopologyRevision := topologyDraftRevision(d.replicationTopology())
	policies := make([]*procmeshv1.ReplicationPolicy, 0, len(st.ReplicationPolicies))
	for _, p := range st.ReplicationPolicies {
		policies = append(policies, replicationPolicyToProtoWithTopology(st, p, currentTopologyRevision))
	}

	// Sort by policy_id for stable output
	sort.Slice(policies, func(i, j int) bool {
		return policies[i].PolicyId < policies[j].PolicyId
	})

	return connect.NewResponse(&procmeshv1.ListPoliciesResponse{
		Policies: policies,
	}), nil
}

// GetPolicy retrieves a specific replication policy.
func (d *DisasterReplicationAPI) GetPolicy(ctx context.Context, req *connect.Request[procmeshv1.GetPolicyRequest]) (*connect.Response[procmeshv1.GetPolicyResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	if d.StateFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}

	st := d.StateFn()
	policy, ok := st.ReplicationPolicies[req.Msg.PolicyId]
	if !ok {
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "policy not found"))
	}

	return connect.NewResponse(&procmeshv1.GetPolicyResponse{
		Policy: replicationPolicyToProtoWithTopology(st, policy, topologyDraftRevision(d.replicationTopology())),
	}), nil
}

// UpdatePolicy updates an existing replication policy.
func (d *DisasterReplicationAPI) UpdatePolicy(ctx context.Context, req *connect.Request[procmeshv1.UpdatePolicyRequest]) (*connect.Response[procmeshv1.UpdatePolicyResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	if req.Msg.Meta == nil || req.Msg.Meta.OperationId == "" {
		return nil, ToConnect(errcode.E(errcode.INVALID, "operation_id required"))
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.UpdatePolicy(ctx, req)
	}
	if d.ApplyFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}

	// Convert routes
	routes := make([]control.ReplicationRoute, 0, len(req.Msg.Routes))
	for _, r := range req.Msg.Routes {
		routes = append(routes, control.ReplicationRoute{
			SourceNodeID:  r.SourceNodeId,
			TargetNodeIDs: r.TargetNodeIds,
		})
	}

	// Convert topology constraints
	constraints := make(map[string]string)
	for k, v := range req.Msg.TopologyConstraints {
		constraints[k] = v
	}

	body := control.ReplicationPolicyPutBody{
		OperationID:           req.Msg.Meta.OperationId,
		PolicyID:              req.Msg.PolicyId,
		Name:                  req.Msg.Name,
		Enabled:               req.Msg.Enabled,
		SourceSelector:        req.Msg.SourceSelector,
		SourceIDs:             req.Msg.SourceIds,
		ReplicaFactor:         int(req.Msg.ReplicaFactor),
		Routes:                routes,
		Trigger:               req.Msg.Trigger,
		PrimaryPolicyIDs:      req.Msg.PrimaryPolicyIds,
		ScheduleCron:          req.Msg.ScheduleCron,
		Timezone:              req.Msg.Timezone,
		RetentionKeepLast:     int(req.Msg.RetentionKeepLast),
		RetentionKeepDays:     int(req.Msg.RetentionKeepDays),
		RetentionMaxBytes:     req.Msg.RetentionMaxBytes,
		MaxConcurrency:        int(req.Msg.MaxConcurrency),
		VerifyAfterCopy:       req.Msg.VerifyAfterCopy,
		BandwidthLimit:        req.Msg.BandwidthLimit,
		TopologyConstraints:   constraints,
		RouteTopologyRevision: topologyDraftRevision(d.replicationTopology()),
		ExpectedRevision:      req.Msg.ExpectedRevision,
	}

	cmd, err := control.EncodeCommand(control.CmdReplicationPolicyPut, body)
	if err != nil {
		return nil, ToConnect(err)
	}

	rec := controlMutation{Action: "replication.route.replace", Resource: "replication_policy:" + req.Msg.PolicyId, OperationID: req.Msg.Meta.OperationId, PolicyID: req.Msg.PolicyId}
	if err := d.ApplyFn(cmd, 5*time.Second); err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	// Read back the policy to get the revision
	st := d.StateFn()
	policy, ok := st.ReplicationPolicies[req.Msg.PolicyId]
	if !ok {
		d.audit(ctx, rec, errcode.E(errcode.NOT_FOUND, "policy not found after apply"))
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "policy not found after apply"))
	}

	d.audit(ctx, rec, nil)
	return connect.NewResponse(&procmeshv1.UpdatePolicyResponse{
		PolicyId: req.Msg.PolicyId,
		Revision: policy.Revision,
	}), nil
}

// DeletePolicy deletes a replication policy.
func (d *DisasterReplicationAPI) DeletePolicy(ctx context.Context, req *connect.Request[procmeshv1.DeletePolicyRequest]) (*connect.Response[procmeshv1.DeletePolicyResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	if req.Msg.Meta == nil || req.Msg.Meta.OperationId == "" {
		return nil, ToConnect(errcode.E(errcode.INVALID, "operation_id required"))
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.DeletePolicy(ctx, req)
	}
	if d.ApplyFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}

	body := control.ReplicationPolicyDeleteBody{
		OperationID: req.Msg.Meta.OperationId,
		PolicyID:    req.Msg.PolicyId,
	}

	cmd, err := control.EncodeCommand(control.CmdReplicationPolicyDelete, body)
	if err != nil {
		return nil, ToConnect(err)
	}

	rec := controlMutation{Action: "replication.policy.delete", Resource: "replication_policy:" + req.Msg.PolicyId, OperationID: req.Msg.Meta.OperationId, PolicyID: req.Msg.PolicyId}
	if err := d.ApplyFn(cmd, 5*time.Second); err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	d.audit(ctx, rec, nil)
	return connect.NewResponse(&procmeshv1.DeletePolicyResponse{
		Deleted: true,
	}), nil
}

// StartRun initiates a replication run.
func (d *DisasterReplicationAPI) StartRun(ctx context.Context, req *connect.Request[procmeshv1.StartRunRequest]) (*connect.Response[procmeshv1.StartRunResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	operationID, _, err := metaOf(req.Msg.GetMeta())
	if err != nil {
		return nil, err
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.StartRun(ctx, req)
	}
	if d.ApplyFn == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "control plane unavailable"))
	}
	term := d.leaderTerm()
	if term == 0 {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "raft leader term unavailable"))
	}

	st := d.state()
	runID := replicationRunID(operationID)
	rec := controlMutation{Action: "replication.run.start", Resource: "replication_run:" + runID, OperationID: operationID, PolicyID: req.Msg.GetPolicyId(), RunID: runID}
	if existing, ok := st.ReplicationRuns[runID]; ok {
		if existing.PolicyID != req.Msg.GetPolicyId() {
			d.audit(ctx, rec, errcode.E(errcode.CONFLICT, "operation already used for another replication policy"))
			return nil, ToConnect(errcode.E(errcode.CONFLICT, "operation already used for another replication policy"))
		}
		d.audit(ctx, rec, nil)
		return startRunResponse(existing), nil
	}

	policy, ok := st.ReplicationPolicies[req.Msg.GetPolicyId()]
	if !ok {
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "replication policy not found"))
	}
	now := d.now()
	sources := replicationSources(policy)
	if len(sources) == 0 || len(policy.Routes) == 0 {
		return nil, ToConnect(errcode.E(errcode.INVALID, "replication routes required"))
	}
	for _, existingRun := range st.ReplicationRuns {
		if existingRun.PolicyID == policy.PolicyID && existingRun.Status == "RUNNING" {
			rec.RunID = existingRun.RunID
			rec.Resource = "replication_run:" + existingRun.RunID
			d.audit(ctx, rec, nil)
			return startRunResponse(existingRun), nil
		}
	}

	run := control.ClusterBackupRun{
		RunID:          runID,
		PolicyID:       policy.PolicyID,
		PolicyRevision: policy.Revision,
		TargetNodeIDs:  sources,
		Status:         "RUNNING",
		CreatedUnix:    now.Unix(),
		StartedUnix:    now.Unix(),
		MaxConcurrency: policy.MaxConcurrency,
		LeaseUntilUnix: now.Add(30 * time.Second).Unix(),
	}
	tasks := make([]control.ClusterBackupTask, 0)
	for _, route := range policy.Routes {
		for _, targetID := range route.TargetNodeIDs {
			tasks = append(tasks, control.ClusterBackupTask{
				RunID:        runID,
				TaskID:       replicationTaskID(runID, route.SourceNodeID, targetID),
				NodeID:       targetID,
				SourceNodeID: route.SourceNodeID,
				Status:       "PENDING",
				UpdatedUnix:  now.Unix(),
			})
		}
	}
	cmd, err := control.EncodeCommand(control.CmdBackupRunCreate, control.CreateRunBody{
		OperationID: operationID,
		Run:         run,
		Tasks:       tasks,
		LeaderTerm:  term,
		Replication: true,
	})
	if err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}
	if err := d.ApplyFn(cmd, 5*time.Second); err != nil {
		if existing, ok := d.state().ReplicationRuns[runID]; ok && existing.PolicyID == policy.PolicyID {
			d.audit(ctx, rec, nil)
			return startRunResponse(existing), nil
		}
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}
	if d.DispatchRun != nil {
		frozen := make([]backup.FrozenReplicationTask, 0, len(tasks))
		for _, task := range tasks {
			frozen = append(frozen, backup.FrozenReplicationTask{TaskID: task.TaskID, SourceNodeID: task.SourceNodeID, TargetNodeID: task.NodeID, SnapshotID: task.SnapshotID, SHA256: task.SHA256, Status: task.Status})
		}
		d.DispatchRun(backup.FrozenReplicationRun{RunID: run.RunID, PolicyID: run.PolicyID, PolicyRevision: run.PolicyRevision, LeaderTerm: term, LeaseExpiresUnix: run.LeaseUntilUnix, MaxConcurrency: run.MaxConcurrency, Tasks: frozen})
	}
	d.audit(ctx, rec, nil)
	return startRunResponse(run), nil
}

type replicationSnapshotRef struct{ SnapshotID, SHA256 string }

func resolveReplicationSnapshotRefs(st control.State, policy control.ReplicationPolicy, request *procmeshv1.StartRunRequest) (map[string]replicationSnapshotRef, error) {
	if request == nil {
		return nil, errcode.E(errcode.INVALID, "snapshot refs required")
	}
	hasPrimary := request.GetPrimaryRunId() != ""
	hasRefs := len(request.GetSnapshotRefs()) != 0
	if policy.Trigger != "MANUAL" {
		return map[string]replicationSnapshotRef{}, nil // scheduler paths bind their own primary results.
	}
	if hasPrimary == hasRefs {
		return nil, errcode.E(errcode.INVALID, "exactly one primary run or snapshot refs required")
	}
	expected := make(map[string]struct{}, len(policy.Routes))
	for _, route := range policy.Routes {
		expected[route.SourceNodeID] = struct{}{}
	}
	refs := make(map[string]replicationSnapshotRef, len(expected))
	if hasPrimary {
		if _, ok := st.BackupRuns[request.GetPrimaryRunId()]; !ok {
			return nil, errcode.E(errcode.NOT_FOUND, "primary backup run not found")
		}
		for _, task := range st.BackupTasks {
			if task.RunID != request.GetPrimaryRunId() || (task.Status != "SUCCESS" && task.Status != "SUCCEEDED") || task.SnapshotID == "" || task.SHA256 == "" {
				continue
			}
			if _, wanted := expected[task.NodeID]; !wanted {
				continue
			}
			refs[task.NodeID] = replicationSnapshotRef{SnapshotID: task.SnapshotID, SHA256: task.SHA256}
		}
	} else {
		for _, ref := range request.GetSnapshotRefs() {
			if ref == nil || ref.GetSourceNodeId() == "" || ref.GetSnapshotId() == "" || len(ref.GetSha256()) != 64 {
				return nil, errcode.E(errcode.INVALID, "invalid snapshot refs")
			}
			if _, wanted := expected[ref.GetSourceNodeId()]; !wanted {
				return nil, errcode.E(errcode.INVALID, "snapshot refs do not match routes")
			}
			if _, duplicate := refs[ref.GetSourceNodeId()]; duplicate {
				return nil, errcode.E(errcode.INVALID, "duplicate snapshot refs")
			}
			refs[ref.GetSourceNodeId()] = replicationSnapshotRef{SnapshotID: ref.GetSnapshotId(), SHA256: ref.GetSha256()}
		}
	}
	if len(refs) != len(expected) {
		return nil, errcode.E(errcode.INVALID, "snapshot refs do not cover all routes")
	}
	return refs, nil
}

// GetRun retrieves a replication run.
func (d *DisasterReplicationAPI) GetRun(ctx context.Context, req *connect.Request[procmeshv1.GetRunRequest]) (*connect.Response[procmeshv1.GetRunResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	st := d.StateFn()

	// Find the run
	run, ok := st.ReplicationRuns[req.Msg.RunId]
	if !ok {
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "replication run not found"))
	}
	// Collect tasks for this run
	tasks := make([]*procmeshv1.ReplicationTask, 0)
	for _, task := range st.ReplicationTasks {
		if task.RunID == run.RunID {
			tasks = append(tasks, &procmeshv1.ReplicationTask{
				TaskId:        task.TaskID,
				RunId:         task.RunID,
				SourceNodeId:  task.SourceNodeID,
				TargetNodeIds: []string{task.NodeID},
				SnapshotId:    task.SnapshotID,
				Status:        task.Status,
				Sha256:        task.SHA256,
				Bytes:         task.Bytes,
				ErrorCode:     task.ErrorCode,
				ErrorSummary:  task.ErrorSummary,
				StartedAt:     0, // Not tracked
				FinishedAt:    task.UpdatedUnix,
			})
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].TaskId < tasks[j].TaskId })

	// Build run response
	protoRun := &procmeshv1.ReplicationRun{
		RunId:          run.RunID,
		PolicyId:       run.PolicyID,
		PolicyRevision: run.PolicyRevision,
		Status:         run.Status,
		Tasks:          tasks,
		StartedAt:      run.StartedUnix,
		FinishedAt:     run.FinishedUnix,
	}

	return connect.NewResponse(&procmeshv1.GetRunResponse{
		Run: protoRun,
	}), nil
}

// ListRuns lists replication runs.
func (d *DisasterReplicationAPI) ListRuns(ctx context.Context, req *connect.Request[procmeshv1.ListRunsRequest]) (*connect.Response[procmeshv1.ListRunsResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	st := d.StateFn()

	// Filter runs by policy_id if specified
	runs := make([]control.ClusterBackupRun, 0)
	for _, run := range st.ReplicationRuns {
		if req.Msg.PolicyId == "" || run.PolicyID == req.Msg.PolicyId {
			runs = append(runs, run)
		}
	}

	// Sort by creation time, most recent first
	sort.Slice(runs, func(i, j int) bool {
		return runs[i].CreatedUnix > runs[j].CreatedUnix
	})

	// Build task map for efficient lookup
	tasksByRun := make(map[string][]*procmeshv1.ReplicationTask)
	for _, task := range st.ReplicationTasks {
		tasksByRun[task.RunID] = append(tasksByRun[task.RunID], &procmeshv1.ReplicationTask{
			TaskId:        task.TaskID,
			RunId:         task.RunID,
			SourceNodeId:  task.SourceNodeID,
			TargetNodeIds: []string{task.NodeID},
			SnapshotId:    task.SnapshotID,
			Status:        task.Status,
			Sha256:        task.SHA256,
			Bytes:         task.Bytes,
			ErrorCode:     task.ErrorCode,
			ErrorSummary:  task.ErrorSummary,
			FinishedAt:    task.UpdatedUnix,
		})
	}
	for runID := range tasksByRun {
		tasks := tasksByRun[runID]
		sort.Slice(tasks, func(i, j int) bool { return tasks[i].TaskId < tasks[j].TaskId })
	}

	// Convert to proto
	protoRuns := make([]*procmeshv1.ReplicationRun, 0, len(runs))
	for _, run := range runs {
		protoRuns = append(protoRuns, &procmeshv1.ReplicationRun{
			RunId:          run.RunID,
			PolicyId:       run.PolicyID,
			PolicyRevision: run.PolicyRevision,
			Status:         run.Status,
			Tasks:          tasksByRun[run.RunID],
			StartedAt:      run.StartedUnix,
			FinishedAt:     run.FinishedUnix,
		})
	}

	return connect.NewResponse(&procmeshv1.ListRunsResponse{
		Runs: protoRuns,
	}), nil
}

// RetryFailedRoutes retries failed replication routes.
func (d *DisasterReplicationAPI) RetryFailedRoutes(ctx context.Context, req *connect.Request[procmeshv1.RetryFailedRoutesRequest]) (*connect.Response[procmeshv1.RetryFailedRoutesResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	operationID, _, err := metaOf(req.Msg.GetMeta())
	if err != nil {
		return nil, err
	}
	if local, cli, err := d.forwardMutation(ctx, req.Header()); !local {
		if err != nil {
			return nil, err
		}
		return cli.RetryFailedRoutes(ctx, req)
	}
	term := d.leaderTerm()
	if term == 0 {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "raft leader term unavailable"))
	}
	st := d.state()

	// Find the run
	run, ok := st.ReplicationRuns[req.Msg.RunId]
	if !ok {
		return nil, ToConnect(errcode.E(errcode.NOT_FOUND, "replication run not found"))
	}
	retriedCount := 0
	for _, task := range st.ReplicationTasks {
		if task.RunID == run.RunID && retryableReplicationFailure(task.Status) {
			retriedCount++
		}
	}

	// Apply retry command to Raft
	now := d.now()
	leaseUntil := now.Add(30 * time.Second).Unix()
	cmd, err := control.EncodeCommand(control.CmdBackupRetryFailedTasks, control.RetryFailedTasksBody{
		OperationID:    operationID,
		RunID:          run.RunID,
		LeaderTerm:     term,
		UpdatedUnix:    now.Unix(),
		LeaseUntilUnix: leaseUntil,
		Replication:    true,
	})
	if err != nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "failed to encode command"))
	}

	rec := controlMutation{Action: "replication.route.retry", Resource: "replication_run:" + run.RunID, OperationID: operationID, PolicyID: run.PolicyID, RunID: run.RunID}
	if err := d.ApplyFn(cmd, 5*time.Second); err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}

	d.audit(ctx, rec, nil)
	if d.DispatchRun != nil {
		st = d.state()
		run = st.ReplicationRuns[run.RunID]
		frozen := make([]backup.FrozenReplicationTask, 0)
		for _, task := range st.ReplicationTasks {
			if task.RunID != run.RunID || !dispatchableRetriedReplicationTask(task) {
				continue
			}
			frozen = append(frozen, backup.FrozenReplicationTask{TaskID: task.TaskID, SourceNodeID: task.SourceNodeID, TargetNodeID: task.NodeID, SnapshotID: task.SnapshotID, SHA256: task.SHA256, Status: task.Status})
		}
		if len(frozen) > 0 {
			d.DispatchRun(backup.FrozenReplicationRun{RunID: run.RunID, PolicyID: run.PolicyID, PolicyRevision: run.PolicyRevision, LeaderTerm: term, LeaseExpiresUnix: run.LeaseUntilUnix, MaxConcurrency: run.MaxConcurrency, Tasks: frozen})
		}
	}
	return connect.NewResponse(&procmeshv1.RetryFailedRoutesResponse{
		RetriedCount: int32(retriedCount),
	}), nil
}

func retryableReplicationFailure(status string) bool {
	switch status {
	case "FAILED", "TIMEOUT", "UNAVAILABLE", "CONFIG_MISSING", "RETENTION_FAILED", "SKIPPED":
		return true
	default:
		return false
	}
}

func dispatchableRetriedReplicationTask(task control.ClusterBackupTask) bool {
	if task.Status != "PENDING" {
		return false
	}
	complete := task.SnapshotID != "" && task.SHA256 != ""
	empty := task.SnapshotID == "" && task.SHA256 == ""
	return complete || empty
}

func (d *DisasterReplicationAPI) audit(ctx context.Context, rec controlMutation, err error) {
	if err != nil {
		rec.Result = "FAILED"
		rec.Error = err.Error()
	} else if rec.Result == "" {
		rec.Result = "SUCCESS"
	}
	localID := d.LocalID
	if localID == "" {
		localID = d.NodeID
	}
	auditControlMutation(ctx, d.Store, localID, rec)
}

func (d *DisasterReplicationAPI) state() control.State {
	if d.StateFn == nil {
		return *control.NewState()
	}
	return d.StateFn()
}

func (d *DisasterReplicationAPI) clusterID() string {
	if d.ClusterIDFn != nil {
		return d.ClusterIDFn()
	}
	return d.ClusterID
}

func (d *DisasterReplicationAPI) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *DisasterReplicationAPI) leaderTerm() uint64 {
	if d.LeaderTerm == nil {
		return 0
	}
	return d.LeaderTerm()
}

func (d *DisasterReplicationAPI) isLeader() bool {
	return d.IsLeader == nil || d.IsLeader()
}

func (d *DisasterReplicationAPI) leaderRoute() (Route, bool) {
	if d.LeaderRoute != nil {
		return d.LeaderRoute()
	}
	if d.Router == nil {
		return Route{}, false
	}
	leaderAddr := ""
	if d.LeaderAddr != nil {
		leaderAddr = d.LeaderAddr()
	}
	if leaderAddr == "" {
		return Route{}, false
	}
	state := d.state()
	for _, node := range d.Router.members() {
		member, ok := state.Members[node.NodeID]
		if !ok || member.RaftAddr != leaderAddr || node.NodeID == d.LocalID {
			continue
		}
		route, err := d.Router.routeForNode(node)
		if err == nil {
			return route, true
		}
	}
	return Route{}, false
}

func (d *DisasterReplicationAPI) forwardMutation(ctx context.Context, header http.Header) (bool, procmeshv1connect.DisasterReplicationServiceClient, error) {
	if d.LocalOnly || d.isLeader() {
		return true, nil, nil
	}
	forwarder, ok := d.Forward.(DisasterReplicationForwarder)
	if !ok || forwarder == nil {
		return false, nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "raft leader unavailable"))
	}
	route, ok := d.leaderRoute()
	if !ok || route.Local {
		return false, nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "raft leader unavailable"))
	}
	stampHop(header, d.LocalID, route.NodeID)
	stampIdentity(header, ctx)
	client, err := forwarder.DisasterReplication(ctx, route)
	if err != nil {
		return false, nil, ToConnect(rpc.MapDialError(err))
	}
	return false, client, nil
}

func replicationSources(policy control.ReplicationPolicy) []string {
	if policy.SourceSelector == "EXPLICIT_NODES" {
		return append([]string(nil), policy.SourceIDs...)
	}
	seen := make(map[string]struct{}, len(policy.Routes))
	sources := make([]string, 0, len(policy.Routes))
	for _, route := range policy.Routes {
		if _, ok := seen[route.SourceNodeID]; ok {
			continue
		}
		seen[route.SourceNodeID] = struct{}{}
		sources = append(sources, route.SourceNodeID)
	}
	sort.Strings(sources)
	return sources
}

func replicationRunID(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return "run-" + hex.EncodeToString(sum[:12])
}

func replicationTaskID(runID, sourceNodeID, targetNodeID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + sourceNodeID + "\x00" + targetNodeID))
	return "task-" + hex.EncodeToString(sum[:12])
}

func startRunResponse(run control.ClusterBackupRun) *connect.Response[procmeshv1.StartRunResponse] {
	return connect.NewResponse(&procmeshv1.StartRunResponse{
		RunId:          run.RunID,
		PolicyId:       run.PolicyID,
		PolicyRevision: run.PolicyRevision,
		StartedAt:      run.StartedUnix,
	})
}

// VerifyReplica verifies replica integrity without executing apply.
func (d *DisasterReplicationAPI) VerifyReplica(ctx context.Context, req *connect.Request[procmeshv1.VerifyReplicaRequest]) (*connect.Response[procmeshv1.VerifyReplicaResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationManage, d.NodeID, true, true); err != nil {
		return nil, err
	}

	if d.PeerStore == nil {
		return nil, ToConnect(errcode.E(errcode.UNAVAILABLE, "peer store unavailable"))
	}

	meta, err := d.PeerStore.GetReplicaMetadata(ctx, req.Msg.SourceNodeId, d.clusterID(), req.Msg.SnapshotId)
	if err != nil {
		if !d.LocalOnly && errcode.Is(err, errcode.NOT_FOUND) {
			response, forwardErr := d.verifyRemoteReplica(ctx, req)
			if forwardErr == nil {
				return response, nil
			}
			if !errcode.Is(forwardErr, errcode.NOT_FOUND) && connect.CodeOf(forwardErr) != connect.CodeNotFound {
				return nil, mapForwardErr(forwardErr)
			}
		}
		return nil, ToConnect(err)
	}

	expected := d.frozenReplicaChecksum(ctx, req.Msg.SourceNodeId, req.Msg.SnapshotId)
	valid := meta.SHA256 != ""
	errs := make([]string, 0, 1)
	if expected != "" && !strings.EqualFold(meta.SHA256, expected) {
		valid = false
		errs = append(errs, "checksum mismatch")
	} else if meta.SHA256 == "" {
		valid = false
		errs = append(errs, "checksum missing")
	}

	rec := controlMutation{
		Action: "replication.verify", Resource: "replication_snapshot:" + req.Msg.SnapshotId,
		SnapshotID: req.Msg.SnapshotId,
	}
	if !valid {
		d.audit(ctx, rec, errcode.E(errcode.INVALID, "replica checksum mismatch"))
	} else {
		d.audit(ctx, rec, nil)
	}
	return connect.NewResponse(&procmeshv1.VerifyReplicaResponse{
		Valid:        valid,
		Sha256:       meta.SHA256,
		ProcessCount: int32(len(meta.ProcessIDs)),
		ProcessIds:   meta.ProcessIDs,
		Errors:       errs,
	}), nil
}

func (d *DisasterReplicationAPI) verifyRemoteReplica(ctx context.Context, req *connect.Request[procmeshv1.VerifyReplicaRequest]) (*connect.Response[procmeshv1.VerifyReplicaResponse], error) {
	targets := make(map[string]struct{})
	for _, task := range d.state().ReplicationTasks {
		if task.SourceNodeID == req.Msg.GetSourceNodeId() && task.SnapshotID == req.Msg.GetSnapshotId() && task.Status == "SUCCEEDED" && task.NodeID != "" && task.NodeID != d.localNodeID() {
			targets[task.NodeID] = struct{}{}
		}
	}
	nodeIDs := make([]string, 0, len(targets))
	for nodeID := range targets {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Strings(nodeIDs)
	if len(nodeIDs) == 0 {
		return nil, errcode.E(errcode.NOT_FOUND, "snapshot not found")
	}
	forwarder, ok := d.Forward.(DisasterReplicationForwarder)
	if !ok || forwarder == nil || d.Members == nil {
		return nil, errcode.E(errcode.UNAVAILABLE, "replica storage unavailable")
	}
	members := make(map[string]cluster.NodeSummary)
	for _, member := range d.Members() {
		members[member.NodeID] = member
	}
	var lastErr error
	for _, nodeID := range nodeIDs {
		member := members[nodeID]
		if member.State != cluster.StateAlive || member.RPCAddress == "" {
			continue
		}
		hopCtx, cancel := context.WithTimeout(ctx, recoverableSnapshotHopTimeout)
		client, err := forwarder.DisasterReplication(hopCtx, Route{NodeID: nodeID, RPC: member.RPCAddress})
		if err == nil {
			forwarded := connect.NewRequest(&procmeshv1.VerifyReplicaRequest{SourceNodeId: req.Msg.GetSourceNodeId(), SnapshotId: req.Msg.GetSnapshotId()})
			for key, values := range req.Header() {
				for _, value := range values {
					forwarded.Header().Add(key, value)
				}
			}
			stampHop(forwarded.Header(), d.localNodeID(), nodeID)
			stampIdentity(forwarded.Header(), ctx)
			var response *connect.Response[procmeshv1.VerifyReplicaResponse]
			response, err = client.VerifyReplica(hopCtx, forwarded)
			if err == nil {
				cancel()
				return response, nil
			}
		}
		cancel()
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errcode.E(errcode.UNAVAILABLE, "replica storage unavailable")
}

func (d *DisasterReplicationAPI) frozenReplicaChecksum(ctx context.Context, sourceNodeID, snapshotID string) string {
	state := d.state()
	for _, task := range state.ReplicationTasks {
		if task.SourceNodeID == sourceNodeID && task.SnapshotID == snapshotID && task.SHA256 != "" {
			return task.SHA256
		}
	}
	for _, task := range state.BackupTasks {
		if task.NodeID == sourceNodeID && task.SnapshotID == snapshotID && task.SHA256 != "" {
			return task.SHA256
		}
	}
	if d.Store != nil && snapshotID != "" {
		rec, err := d.Store.GetBackup(ctx, snapshotID)
		if err == nil && rec.SHA256 != "" && (rec.NodeID == sourceNodeID || rec.SourceNodeID == sourceNodeID) {
			return rec.SHA256
		}
	}
	return ""
}

// ListRecoverableSnapshots lists disaster-replication snapshots available for
// recovery. Public requests aggregate every admitted Agent; internal hops set
// LocalOnly and return only that Agent's inventory.
func (d *DisasterReplicationAPI) ListRecoverableSnapshots(ctx context.Context, req *connect.Request[procmeshv1.ListRecoverableSnapshotsRequest]) (*connect.Response[procmeshv1.ListRecoverableSnapshotsResponse], error) {
	if err := requirePerm(ctx, d.Auth, auth.PermReplicationRead, d.NodeID, false, true); err != nil {
		return nil, err
	}

	local, err := d.listLocalRecoverableSnapshots(ctx)
	if err != nil {
		return nil, ToConnect(err)
	}
	nowMs := d.now().UnixMilli()
	localID := d.localNodeID()
	for _, snapshot := range local {
		snapshot.Freshness = freshness.LIVE
		snapshot.LastUpdatedUnixMs = nowMs
	}
	localStatus := &procmeshv1.ReplicaInventoryStatus{NodeId: localID, Freshness: freshness.LIVE, LastUpdatedUnixMs: nowMs}
	if d.LocalOnly {
		return connect.NewResponse(&procmeshv1.ListRecoverableSnapshotsResponse{Snapshots: local, InventoryStatuses: []*procmeshv1.ReplicaInventoryStatus{localStatus}}), nil
	}

	inventories := map[string][]*procmeshv1.ReplicaSnapshot{localID: local}
	statuses := map[string]*procmeshv1.ReplicaInventoryStatus{localID: localStatus}
	d.storeReplicaInventory(localID, local, nowMs)
	d.aggregateReplicaInventories(ctx, req, inventories, statuses)
	return connect.NewResponse(&procmeshv1.ListRecoverableSnapshotsResponse{
		Snapshots:         mergeReplicaInventories(inventories),
		InventoryStatuses: sortedReplicaInventoryStatuses(statuses),
	}), nil
}

func (d *DisasterReplicationAPI) PrepareRecoverableSnapshotRestore(ctx context.Context, req *connect.Request[procmeshv1.PrepareRecoverableSnapshotRestoreRequest]) (*connect.Response[procmeshv1.PrepareRecoverableSnapshotRestoreResponse], error) {
	if req.Msg.GetSourceNodeId() == "" || req.Msg.GetSnapshotId() == "" || req.Msg.GetSha256() == "" {
		return nil, ToConnect(errcode.E(errcode.INVALID, "source_node_id, snapshot_id and sha256 required"))
	}
	if err := requireAnyPerm(ctx, d.Auth, auth.PermBackupManage); err != nil {
		return nil, err
	}
	if req.Msg.GetSourceNodeId() != d.localNodeID() {
		client, route, err := d.recoveryOwnerClient(ctx, req.Msg.GetSourceNodeId())
		if err != nil {
			return nil, ToConnect(err)
		}
		stampHop(req.Header(), d.localNodeID(), route.NodeID)
		stampIdentity(req.Header(), ctx)
		hopCtx, cancel := context.WithTimeout(ctx, rpc.UnaryTimeout)
		defer cancel()
		response, err := client.PrepareRecoverableSnapshotRestore(hopCtx, req)
		if err != nil {
			return nil, mapForwardErr(err)
		}
		return response, nil
	}
	meta, snapshot, _, selectedStorage, fetchedFromPeer, err := d.loadRecoverableSnapshot(ctx, req.Msg.GetSnapshotId(), req.Msg.GetSha256(), req.Msg.GetStorageNodeId(), false)
	if err != nil {
		return nil, ToConnect(err)
	}
	candidates := make([]*procmeshv1.RecoverableRestoreCandidate, 0, len(snapshot.Processes))
	for _, dump := range snapshot.Processes {
		candidate := &procmeshv1.RecoverableRestoreCandidate{
			ProcessId: dump.ProcessID, ProcessName: dump.Name, SnapshotRevision: dump.MaxRevision,
		}
		current, exists, authorizeErr := d.authorizeRecoverableRestoreGroup(ctx, dump, false)
		if authorizeErr != nil {
			return nil, authorizeErr
		}
		if exists {
			candidate.CurrentExists = true
			candidate.CurrentRevision = current.LatestRevision
		}
		candidates = append(candidates, candidate)
	}
	return connect.NewResponse(&procmeshv1.PrepareRecoverableSnapshotRestoreResponse{
		Snapshot: replicaSnapshotFromMeta(meta, d.localNodeID(), selectedStorage), Candidates: candidates,
		SelectedStorageNodeId: selectedStorage, OwnerCopy: !fetchedFromPeer,
	}), nil
}

func (d *DisasterReplicationAPI) RestoreRecoverableSnapshot(ctx context.Context, req *connect.Request[procmeshv1.RestoreRecoverableSnapshotRequest]) (*connect.Response[procmeshv1.RestoreRecoverableSnapshotResponse], error) {
	if req.Msg.GetSourceNodeId() == "" || req.Msg.GetSnapshotId() == "" || req.Msg.GetSha256() == "" {
		return nil, ToConnect(errcode.E(errcode.INVALID, "source_node_id, snapshot_id and sha256 required"))
	}
	if err := requireAnyPerm(ctx, d.Auth, auth.PermBackupManage); err != nil {
		return nil, err
	}
	opID, operator, err := metaOf(req.Msg.GetMeta())
	if err != nil {
		return nil, err
	}
	if len(req.Msg.GetTargets()) == 0 {
		return nil, ToConnect(errcode.E(errcode.INVALID, "targets required"))
	}
	if req.Msg.GetSourceNodeId() != d.localNodeID() {
		client, route, err := d.recoveryOwnerClient(ctx, req.Msg.GetSourceNodeId())
		if err != nil {
			return nil, ToConnect(err)
		}
		stampHop(req.Header(), d.localNodeID(), route.NodeID)
		stampIdentity(req.Header(), ctx)
		hopCtx, cancel := context.WithTimeout(ctx, rpc.MutationTimeout)
		defer cancel()
		response, err := client.RestoreRecoverableSnapshot(hopCtx, req)
		if err != nil {
			return nil, mapForwardErr(err)
		}
		return response, nil
	}
	rec := controlMutation{Action: "backup.restore", Resource: "replication_snapshot:" + req.Msg.GetSnapshotId(), OperationID: opID, SnapshotID: req.Msg.GetSnapshotId()}
	_, snapshot, _, selectedStorage, fetchedFromPeer, err := d.loadRecoverableSnapshot(ctx, req.Msg.GetSnapshotId(), req.Msg.GetSha256(), req.Msg.GetStorageNodeId(), true)
	if err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}
	byID := make(map[string]backup.ProcessDump, len(snapshot.Processes))
	for _, dump := range snapshot.Processes {
		byID[dump.ProcessID] = dump
	}
	for _, target := range req.Msg.GetTargets() {
		dump, ok := byID[target.GetProcessId()]
		if !ok {
			err := errcode.E(errcode.INVALID, "process not in snapshot")
			d.audit(ctx, rec, err)
			return nil, ToConnect(err)
		}
		if _, _, err := d.authorizeRecoverableRestoreGroup(ctx, dump, true); err != nil {
			d.audit(ctx, rec, err)
			return nil, err
		}
	}
	operator = operatorOf(ctx, operator)
	results, err := d.Backup.Restore(ctx, req.Msg.GetSnapshotId(), backup.ReplicaSinkName, opID, operator, protoRestoreTargets(req.Msg.GetTargets()))
	if err != nil {
		d.audit(ctx, rec, err)
		return nil, ToConnect(err)
	}
	d.audit(ctx, rec, nil)
	return connect.NewResponse(&procmeshv1.RestoreRecoverableSnapshotResponse{
		Results: protoRestoreResults(results), RestoredFromNodeId: selectedStorage, FetchedFromPeer: fetchedFromPeer,
	}), nil
}

func (d *DisasterReplicationAPI) authorizeRecoverableRestoreGroup(ctx context.Context, dump backup.ProcessDump, write bool) (process.ProcessSpec, bool, error) {
	raw, err := backup.LatestSpec(dump)
	if err != nil {
		return process.ProcessSpec{}, false, ToConnect(err)
	}
	var snapshotSpec process.ProcessSpec
	if err := json.Unmarshal(raw, &snapshotSpec); err != nil {
		return process.ProcessSpec{}, false, ToConnect(errcode.E(errcode.INVALID, "invalid process spec in snapshot"))
	}
	current, getErr := d.Backup.Apply.GetSpec(ctx, dump.ProcessID)
	exists := getErr == nil
	if getErr != nil && !errcode.Is(getErr, errcode.NOT_FOUND) {
		return process.ProcessSpec{}, false, ToConnect(getErr)
	}
	existingGroup := ""
	if exists {
		existingGroup = current.Group
	}
	if err := authorizeApplyGroups(ctx, d.Auth, auth.PermBackupManage, d.localNodeID(), existingGroup, snapshotSpec.Group, exists, write, true); err != nil {
		return process.ProcessSpec{}, false, err
	}
	return current, exists, nil
}

func (d *DisasterReplicationAPI) recoveryOwnerClient(ctx context.Context, ownerNodeID string) (procmeshv1connect.DisasterReplicationServiceClient, Route, error) {
	if d.LocalOnly {
		return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
	}
	forwarder, ok := d.Forward.(DisasterReplicationForwarder)
	if !ok || forwarder == nil {
		return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
	}
	state := d.state()
	if member, ok := state.Members[ownerNodeID]; !ok || member.Status != control.MemberAdmitted {
		return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
	}
	var route Route
	var err error
	if d.Router != nil {
		route, err = d.Router.Resolve(ctx, "", "", ownerNodeID)
	} else {
		if d.Members == nil {
			return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
		}
		for _, member := range d.Members() {
			if member.NodeID == ownerNodeID && member.State == cluster.StateAlive && member.RPCAddress != "" {
				route = Route{NodeID: ownerNodeID, RPC: member.RPCAddress}
				break
			}
		}
		if route.RPC == "" {
			return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
		}
	}
	if err != nil || route.Local || route.NodeID != ownerNodeID {
		return nil, Route{}, errcode.E(errcode.UNAVAILABLE, "owner unreachable")
	}
	client, err := forwarder.DisasterReplication(ctx, route)
	if err != nil {
		return nil, Route{}, rpc.MapDialError(err)
	}
	return client, route, nil
}

func (d *DisasterReplicationAPI) loadRecoverableSnapshot(ctx context.Context, snapshotID, expectedSHA256, storageNodeID string, hydrate bool) (backup.Meta, backup.Snapshot, []byte, string, bool, error) {
	if d.Backup == nil || d.Backup.Apply == nil {
		return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.UNAVAILABLE, "backup engine unavailable")
	}
	if storageNodeID != "" && storageNodeID != d.localNodeID() {
		return d.fetchRecoverableSnapshot(ctx, snapshotID, expectedSHA256, storageNodeID, hydrate)
	}
	meta, payload, err := d.Backup.Get(ctx, snapshotID, backup.ReplicaSinkName)
	if err == nil {
		if meta.ClusterID != d.clusterID() || meta.NodeID != d.localNodeID() || meta.SnapshotID != snapshotID || !strings.EqualFold(meta.SHA256, expectedSHA256) {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.CONFLICT, "snapshot identity or checksum mismatch")
		}
		snapshot, decodeErr := backup.Decode(payload)
		if decodeErr != nil {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, decodeErr
		}
		if snapshot.ClusterID != d.clusterID() || snapshot.NodeID != d.localNodeID() || snapshot.SnapshotID != snapshotID {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.CONFLICT, "snapshot identity mismatch")
		}
		return meta, snapshot, payload, d.localNodeID(), false, nil
	}
	if !errcode.Is(err, errcode.NOT_FOUND) {
		return backup.Meta{}, backup.Snapshot{}, nil, "", false, err
	}
	return d.fetchRecoverableSnapshot(ctx, snapshotID, expectedSHA256, storageNodeID, hydrate)
}

func (d *DisasterReplicationAPI) fetchRecoverableSnapshot(ctx context.Context, snapshotID, expectedSHA256, storageNodeID string, hydrate bool) (backup.Meta, backup.Snapshot, []byte, string, bool, error) {
	forwarder, ok := d.Forward.(PeerReplicationForwarder)
	if !ok || forwarder == nil || d.Members == nil {
		return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.UNAVAILABLE, "replica storage unavailable")
	}
	state := d.state()
	allowed := make(map[string]struct{})
	for _, task := range state.ReplicationTasks {
		if task.Status == "SUCCEEDED" && task.SourceNodeID == d.localNodeID() && task.SnapshotID == snapshotID && strings.EqualFold(task.SHA256, expectedSHA256) && task.NodeID != "" && task.NodeID != d.localNodeID() {
			allowed[task.NodeID] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.UNAVAILABLE, "replica storage unavailable")
	}
	members := make(map[string]cluster.NodeSummary)
	for _, member := range d.Members() {
		members[member.NodeID] = member
	}
	nodeIDs := make([]string, 0, len(allowed))
	if storageNodeID != "" && storageNodeID != d.localNodeID() {
		if _, ok := allowed[storageNodeID]; !ok {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.UNAVAILABLE, "selected replica storage unavailable")
		}
		nodeIDs = append(nodeIDs, storageNodeID)
	} else {
		for nodeID := range allowed {
			nodeIDs = append(nodeIDs, nodeID)
		}
		sort.Strings(nodeIDs)
	}
	var lastErr error
	for _, nodeID := range nodeIDs {
		controlMember, admitted := state.Members[nodeID]
		member := members[nodeID]
		if !admitted || controlMember.Status != control.MemberAdmitted || member.State != cluster.StateAlive || member.RPCAddress == "" {
			continue
		}
		client, dialErr := forwarder.PeerReplication(ctx, Route{NodeID: nodeID, RPC: member.RPCAddress})
		if dialErr != nil {
			lastErr = rpc.MapDialError(dialErr)
			continue
		}
		hopCtx, cancel := context.WithTimeout(ctx, rpc.MutationTimeout)
		response, fetchErr := client.FetchSnapshot(hopCtx, connect.NewRequest(&procmeshv1.FetchSnapshotRequest{
			SourceNodeId: d.localNodeID(), ClusterId: d.clusterID(), SnapshotId: snapshotID, Sha256: expectedSHA256,
		}))
		cancel()
		if fetchErr != nil {
			lastErr = rpc.MapCallError(fetchErr)
			continue
		}
		msg := response.Msg
		if msg.GetSourceNodeId() != d.localNodeID() || msg.GetClusterId() != d.clusterID() || msg.GetSnapshotId() != snapshotID || !strings.EqualFold(msg.GetSha256(), expectedSHA256) {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.CONFLICT, "fetched snapshot identity or checksum mismatch")
		}
		snapshot, decodeErr := backup.Decode(msg.GetPayload())
		if decodeErr != nil || snapshot.NodeID != d.localNodeID() || snapshot.ClusterID != d.clusterID() || snapshot.SnapshotID != snapshotID {
			return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.CONFLICT, "fetched snapshot identity mismatch")
		}
		meta := backup.MetaFromSnapshot(snapshot)
		meta.SHA256 = msg.GetSha256()
		meta.Bytes = int64(len(msg.GetPayload()))
		meta.Sink = backup.ReplicaSinkName
		if hydrate {
			meta, decodeErr = d.Backup.HydrateReplica(ctx, snapshotID, expectedSHA256, msg.GetPayload())
			if decodeErr != nil {
				return backup.Meta{}, backup.Snapshot{}, nil, "", false, decodeErr
			}
		}
		return meta, snapshot, msg.GetPayload(), nodeID, true, nil
	}
	if lastErr != nil {
		return backup.Meta{}, backup.Snapshot{}, nil, "", false, lastErr
	}
	return backup.Meta{}, backup.Snapshot{}, nil, "", false, errcode.E(errcode.UNAVAILABLE, "replica storage unavailable")
}

func (d *DisasterReplicationAPI) listLocalRecoverableSnapshots(ctx context.Context) ([]*procmeshv1.ReplicaSnapshot, error) {
	if d.PeerStore == nil {
		return nil, errcode.E(errcode.UNAVAILABLE, "peer store unavailable")
	}
	clusterID := d.clusterID()
	storageNodeID := d.localNodeID()
	merged := make(map[string]*procmeshv1.ReplicaSnapshot)
	if d.SnapshotLister != nil {
		metas, err := d.SnapshotLister.ListLocal(ctx)
		if err != nil {
			return nil, err
		}
		for _, meta := range metas {
			if meta.Sink != backup.ReplicaSinkName || meta.ClusterID != clusterID {
				continue
			}
			owner := meta.SourceNodeID
			if owner == "" {
				owner = meta.NodeID
			}
			if owner == "" || meta.SnapshotID == "" || meta.SHA256 == "" {
				continue
			}
			key := owner + "\x00" + meta.SnapshotID + "\x00" + meta.SHA256
			merged[key] = replicaSnapshotFromMeta(meta, owner, storageNodeID)
		}
	}
	listed, err := d.PeerStore.ListAllSnapshots(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	for _, item := range listed {
		meta, err := d.PeerStore.GetReplicaMetadata(ctx, item.SourceNodeID, clusterID, item.SnapshotID)
		if err != nil {
			continue
		}
		owner := item.SourceNodeID
		key := owner + "\x00" + meta.SnapshotID + "\x00" + meta.SHA256
		merged[key] = replicaSnapshotFromMeta(meta, owner, storageNodeID)
	}
	out := make([]*procmeshv1.ReplicaSnapshot, 0, len(merged))
	for _, snapshot := range merged {
		out = append(out, snapshot)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceNodeId == out[j].SourceNodeId {
			if out[i].SnapshotId == out[j].SnapshotId {
				return out[i].Sha256 < out[j].Sha256
			}
			return out[i].SnapshotId < out[j].SnapshotId
		}
		return out[i].SourceNodeId < out[j].SourceNodeId
	})
	return out, nil
}

func replicaSnapshotFromMeta(meta backup.Meta, owner, storageNodeID string) *procmeshv1.ReplicaSnapshot {
	return &procmeshv1.ReplicaSnapshot{
		SnapshotId: meta.SnapshotID, ClusterId: meta.ClusterID, SourceNodeId: owner,
		Sha256: meta.SHA256, CreatedAt: meta.CreatedAt.Unix(), ProcessCount: int32(len(meta.ProcessIDs)),
		ProcessIds: append([]string(nil), meta.ProcessIDs...), StorageNodeIds: []string{storageNodeID},
	}
}

func (d *DisasterReplicationAPI) localNodeID() string {
	if d.LocalID != "" {
		return d.LocalID
	}
	return d.NodeID
}

func (d *DisasterReplicationAPI) aggregateReplicaInventories(ctx context.Context, req *connect.Request[procmeshv1.ListRecoverableSnapshotsRequest], inventories map[string][]*procmeshv1.ReplicaSnapshot, statuses map[string]*procmeshv1.ReplicaInventoryStatus) {
	forwarder, ok := d.Forward.(DisasterReplicationForwarder)
	if !ok {
		forwarder = nil
	}
	state := d.state()
	members := make(map[string]cluster.NodeSummary)
	if d.Members != nil {
		for _, member := range d.Members() {
			members[member.NodeID] = member
		}
	}
	var mu sync.Mutex
	var group errgroup.Group
	for nodeID, memberState := range state.Members {
		if memberState.Status != control.MemberAdmitted || nodeID == "" || nodeID == d.localNodeID() {
			continue
		}
		nodeID := nodeID
		member := members[nodeID]
		if member.State != cluster.StateAlive || member.RPCAddress == "" || forwarder == nil {
			mu.Lock()
			d.addUnavailableReplicaInventory(nodeID, member, inventories, statuses)
			mu.Unlock()
			continue
		}
		group.Go(func() error {
			hopCtx, cancel := context.WithTimeout(ctx, recoverableSnapshotHopTimeout)
			defer cancel()
			client, err := forwarder.DisasterReplication(hopCtx, Route{NodeID: nodeID, RPC: member.RPCAddress})
			if err == nil {
				forwarded := connect.NewRequest(&procmeshv1.ListRecoverableSnapshotsRequest{})
				for key, values := range req.Header() {
					for _, value := range values {
						forwarded.Header().Add(key, value)
					}
				}
				stampHop(forwarded.Header(), d.localNodeID(), nodeID)
				stampIdentity(forwarded.Header(), ctx)
				var response *connect.Response[procmeshv1.ListRecoverableSnapshotsResponse]
				response, err = client.ListRecoverableSnapshots(hopCtx, forwarded)
				if err == nil && response != nil && response.Msg != nil {
					nowMs := d.now().UnixMilli()
					snapshots := cloneReplicaSnapshots(response.Msg.GetSnapshots())
					for _, snapshot := range snapshots {
						snapshot.Freshness = freshness.LIVE
						snapshot.LastUpdatedUnixMs = nowMs
					}
					mu.Lock()
					inventories[nodeID] = snapshots
					statuses[nodeID] = &procmeshv1.ReplicaInventoryStatus{NodeId: nodeID, Freshness: freshness.LIVE, LastUpdatedUnixMs: nowMs}
					d.storeReplicaInventory(nodeID, snapshots, nowMs)
					mu.Unlock()
					return nil
				}
			}
			mu.Lock()
			d.addUnavailableReplicaInventory(nodeID, member, inventories, statuses)
			mu.Unlock()
			return nil
		})
	}
	_ = group.Wait()
}

func (d *DisasterReplicationAPI) addUnavailableReplicaInventory(nodeID string, member cluster.NodeSummary, inventories map[string][]*procmeshv1.ReplicaSnapshot, statuses map[string]*procmeshv1.ReplicaInventoryStatus) {
	cached, ok := d.loadReplicaInventory(nodeID)
	if ok {
		snapshots := cloneReplicaSnapshots(cached.snapshots)
		for _, snapshot := range snapshots {
			snapshot.Freshness = freshness.STALE
			snapshot.LastUpdatedUnixMs = cached.lastUpdated
		}
		inventories[nodeID] = snapshots
		statuses[nodeID] = &procmeshv1.ReplicaInventoryStatus{NodeId: nodeID, Freshness: freshness.STALE, LastUpdatedUnixMs: cached.lastUpdated, ErrorCode: string(errcode.UNAVAILABLE)}
		return
	}
	statuses[nodeID] = &procmeshv1.ReplicaInventoryStatus{NodeId: nodeID, Freshness: freshness.UNKNOWN, LastUpdatedUnixMs: member.LastUpdatedUnixMs, ErrorCode: string(errcode.UNAVAILABLE)}
}

func (d *DisasterReplicationAPI) storeReplicaInventory(nodeID string, snapshots []*procmeshv1.ReplicaSnapshot, lastUpdated int64) {
	d.inventoryMu.Lock()
	defer d.inventoryMu.Unlock()
	if d.inventoryCache == nil {
		d.inventoryCache = make(map[string]cachedReplicaInventory)
	}
	d.inventoryCache[nodeID] = cachedReplicaInventory{snapshots: cloneReplicaSnapshots(snapshots), lastUpdated: lastUpdated}
}

func (d *DisasterReplicationAPI) loadReplicaInventory(nodeID string) (cachedReplicaInventory, bool) {
	d.inventoryMu.Lock()
	defer d.inventoryMu.Unlock()
	cached, ok := d.inventoryCache[nodeID]
	return cachedReplicaInventory{snapshots: cloneReplicaSnapshots(cached.snapshots), lastUpdated: cached.lastUpdated}, ok
}

func cloneReplicaSnapshots(in []*procmeshv1.ReplicaSnapshot) []*procmeshv1.ReplicaSnapshot {
	out := make([]*procmeshv1.ReplicaSnapshot, 0, len(in))
	for _, snapshot := range in {
		if snapshot == nil {
			continue
		}
		copy := *snapshot
		copy.ProcessIds = append([]string(nil), snapshot.ProcessIds...)
		copy.StorageNodeIds = append([]string(nil), snapshot.StorageNodeIds...)
		out = append(out, &copy)
	}
	return out
}

func mergeReplicaInventories(inventories map[string][]*procmeshv1.ReplicaSnapshot) []*procmeshv1.ReplicaSnapshot {
	merged := make(map[string]*procmeshv1.ReplicaSnapshot)
	for storageNodeID, snapshots := range inventories {
		for _, snapshot := range snapshots {
			key := snapshot.GetClusterId() + "\x00" + snapshot.GetSourceNodeId() + "\x00" + snapshot.GetSnapshotId() + "\x00" + snapshot.GetSha256()
			current, ok := merged[key]
			if !ok {
				current = cloneReplicaSnapshots([]*procmeshv1.ReplicaSnapshot{snapshot})[0]
				current.StorageNodeIds = nil
				merged[key] = current
			}
			locations := snapshot.GetStorageNodeIds()
			if len(locations) == 0 {
				locations = []string{storageNodeID}
			}
			for _, location := range locations {
				if !containsString(current.StorageNodeIds, location) {
					current.StorageNodeIds = append(current.StorageNodeIds, location)
				}
			}
			if snapshot.GetFreshness() == freshness.LIVE || current.GetFreshness() == "" {
				current.Freshness = snapshot.GetFreshness()
				current.LastUpdatedUnixMs = snapshot.GetLastUpdatedUnixMs()
			}
		}
	}
	out := make([]*procmeshv1.ReplicaSnapshot, 0, len(merged))
	for _, snapshot := range merged {
		sort.Strings(snapshot.StorageNodeIds)
		out = append(out, snapshot)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceNodeId == out[j].SourceNodeId {
			return out[i].SnapshotId < out[j].SnapshotId
		}
		return out[i].SourceNodeId < out[j].SourceNodeId
	})
	return out
}

func containsString(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

func sortedReplicaInventoryStatuses(statuses map[string]*procmeshv1.ReplicaInventoryStatus) []*procmeshv1.ReplicaInventoryStatus {
	out := make([]*procmeshv1.ReplicaInventoryStatus, 0, len(statuses))
	for _, status := range statuses {
		out = append(out, status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetNodeId() < out[j].GetNodeId() })
	return out
}

// Helper functions

func replicationPolicyToProto(p control.ReplicationPolicy) *procmeshv1.ReplicationPolicy {
	routes := make([]*procmeshv1.ReplicationRoute, 0, len(p.Routes))
	for _, r := range p.Routes {
		routes = append(routes, &procmeshv1.ReplicationRoute{
			SourceNodeId:  r.SourceNodeID,
			TargetNodeIds: r.TargetNodeIDs,
		})
	}

	constraints := make(map[string]string)
	for k, v := range p.TopologyConstraints {
		constraints[k] = v
	}

	return &procmeshv1.ReplicationPolicy{
		PolicyId:              p.PolicyID,
		Name:                  p.Name,
		Enabled:               p.Enabled,
		SourceSelector:        p.SourceSelector,
		SourceIds:             p.SourceIDs,
		ReplicaFactor:         int32(p.ReplicaFactor),
		Routes:                routes,
		Trigger:               p.Trigger,
		PrimaryPolicyIds:      p.PrimaryPolicyIDs,
		ScheduleCron:          p.ScheduleCron,
		Timezone:              p.Timezone,
		RetentionKeepLast:     int32(p.RetentionKeepLast),
		RetentionKeepDays:     int32(p.RetentionKeepDays),
		RetentionMaxBytes:     p.RetentionMaxBytes,
		MaxConcurrency:        int32(p.MaxConcurrency),
		VerifyAfterCopy:       p.VerifyAfterCopy,
		BandwidthLimit:        p.BandwidthLimit,
		TopologyConstraints:   constraints,
		Revision:              p.Revision,
		RouteTopologyRevision: p.RouteTopologyRevision,
	}
}

func replicationPolicyToProtoWithTopology(st control.State, p control.ReplicationPolicy, currentRevision int64) *procmeshv1.ReplicationPolicy {
	out := replicationPolicyToProto(p)
	desired := replicationDesiredSources(st, p)
	routed := make(map[string]struct{}, len(p.Routes))
	invalid := make(map[string]struct{})
	for _, route := range p.Routes {
		routed[route.SourceNodeID] = struct{}{}
		if !replicationMemberAdmitted(st, route.SourceNodeID) {
			invalid[route.SourceNodeID] = struct{}{}
		}
		for _, targetID := range route.TargetNodeIDs {
			if !replicationMemberAdmitted(st, targetID) {
				invalid[targetID] = struct{}{}
			}
		}
	}
	for sourceID := range desired {
		if _, ok := routed[sourceID]; !ok {
			out.MissingSourceIds = append(out.MissingSourceIds, sourceID)
		}
	}
	for sourceID := range routed {
		if _, ok := desired[sourceID]; !ok {
			out.ExtraSourceIds = append(out.ExtraSourceIds, sourceID)
		}
	}
	for nodeID := range invalid {
		out.InvalidRouteNodeIds = append(out.InvalidRouteNodeIds, nodeID)
	}
	sort.Strings(out.MissingSourceIds)
	sort.Strings(out.ExtraSourceIds)
	sort.Strings(out.InvalidRouteNodeIds)

	switch {
	case len(out.MissingSourceIds) > 0 || len(out.ExtraSourceIds) > 0 || len(out.InvalidRouteNodeIds) > 0:
		out.TopologyStatus = "STALE"
	case p.RouteTopologyRevision == 0:
		out.TopologyStatus = "UNKNOWN"
	case p.RouteTopologyRevision != currentRevision:
		out.TopologyStatus = "STALE"
	default:
		out.TopologyStatus = "CURRENT"
	}
	return out
}

func replicationDesiredSources(st control.State, p control.ReplicationPolicy) map[string]struct{} {
	desired := make(map[string]struct{})
	switch p.SourceSelector {
	case "ALL_ADMITTED":
		for nodeID, member := range st.Members {
			if member.Status == control.MemberAdmitted {
				desired[nodeID] = struct{}{}
			}
		}
	case "EXPLICIT_NODES":
		for _, nodeID := range p.SourceIDs {
			desired[nodeID] = struct{}{}
		}
	case "AGENT_GROUP":
		for _, groupID := range p.SourceIDs {
			group, ok := st.AgentGroups[groupID]
			if !ok {
				continue
			}
			for _, nodeID := range group.MemberIDs {
				if replicationMemberAdmitted(st, nodeID) {
					desired[nodeID] = struct{}{}
				}
			}
		}
	}
	return desired
}

func replicationMemberAdmitted(st control.State, nodeID string) bool {
	member, ok := st.Members[nodeID]
	return ok && member.Status == control.MemberAdmitted
}

func computePolicyDraftHashForTopology(req *procmeshv1.GeneratePolicyDraftRequest, topologyRevision int64) string {
	sourceIDs := append([]string{}, req.SourceIds...)
	primaryPolicyIDs := append([]string{}, req.PrimaryPolicyIds...)
	sort.Strings(sourceIDs)
	sort.Strings(primaryPolicyIDs)
	topologyConstraints := make(map[string]string, len(req.TopologyConstraints))
	for key, value := range req.TopologyConstraints {
		topologyConstraints[key] = value
	}

	data := struct {
		Version             int               `json:"version"`
		Name                string            `json:"name"`
		Enabled             bool              `json:"enabled"`
		SourceSelector      string            `json:"source_selector"`
		SourceIDs           []string          `json:"source_ids"`
		ReplicaFactor       int32             `json:"replica_factor"`
		Trigger             string            `json:"trigger"`
		PrimaryPolicyIDs    []string          `json:"primary_policy_ids"`
		ScheduleCron        string            `json:"schedule_cron"`
		Timezone            string            `json:"timezone"`
		RetentionKeepLast   int32             `json:"retention_keep_last"`
		RetentionKeepDays   int32             `json:"retention_keep_days"`
		RetentionMaxBytes   int64             `json:"retention_max_bytes"`
		MaxConcurrency      int32             `json:"max_concurrency"`
		VerifyAfterCopy     bool              `json:"verify_after_copy"`
		BandwidthLimit      int64             `json:"bandwidth_limit"`
		TopologyConstraints map[string]string `json:"topology_constraints"`
		TopologyRevision    int64             `json:"topology_revision"`
	}{
		Version: 2, Name: req.Name, Enabled: req.Enabled, SourceSelector: req.SourceSelector,
		SourceIDs: sourceIDs, ReplicaFactor: req.ReplicaFactor, Trigger: req.Trigger,
		PrimaryPolicyIDs: primaryPolicyIDs, ScheduleCron: req.ScheduleCron, Timezone: req.Timezone,
		RetentionKeepLast: req.RetentionKeepLast, RetentionKeepDays: req.RetentionKeepDays,
		RetentionMaxBytes: req.RetentionMaxBytes, MaxConcurrency: req.MaxConcurrency,
		VerifyAfterCopy: req.VerifyAfterCopy, BandwidthLimit: req.BandwidthLimit,
		TopologyConstraints: topologyConstraints, TopologyRevision: topologyRevision,
	}
	jsonData, _ := json.Marshal(data)
	hash := sha256.Sum256(jsonData)
	return hex.EncodeToString(hash[:])
}

func computeLegacyDraftHash(req *procmeshv1.GeneratePolicyDraftRequest, routes []*procmeshv1.ReplicationRoute) string {
	return computeLegacyDraftHashForTopology(req, routes, 0)
}

func computeLegacyDraftHashForTopology(req *procmeshv1.GeneratePolicyDraftRequest, routes []*procmeshv1.ReplicationRoute, topologyRevision int64) string {
	// Sort routes for deterministic hash
	sortedRoutes := make([]*procmeshv1.ReplicationRoute, len(routes))
	copy(sortedRoutes, routes)
	sort.Slice(sortedRoutes, func(i, j int) bool {
		return sortedRoutes[i].SourceNodeId < sortedRoutes[j].SourceNodeId
	})

	// Create a canonical representation
	data := map[string]interface{}{
		"name":                 req.Name,
		"enabled":              req.Enabled,
		"source_selector":      req.SourceSelector,
		"source_ids":           req.SourceIds,
		"replica_factor":       req.ReplicaFactor,
		"routes":               sortedRoutes,
		"trigger":              req.Trigger,
		"primary_policy_ids":   req.PrimaryPolicyIds,
		"schedule_cron":        req.ScheduleCron,
		"timezone":             req.Timezone,
		"retention_keep_last":  req.RetentionKeepLast,
		"retention_keep_days":  req.RetentionKeepDays,
		"retention_max_bytes":  req.RetentionMaxBytes,
		"max_concurrency":      req.MaxConcurrency,
		"verify_after_copy":    req.VerifyAfterCopy,
		"bandwidth_limit":      req.BandwidthLimit,
		"topology_constraints": req.TopologyConstraints,
		"topology_revision":    topologyRevision,
	}

	jsonData, _ := json.Marshal(data)
	hash := sha256.Sum256(jsonData)
	return hex.EncodeToString(hash[:])
}

func (d *DisasterReplicationAPI) replicationTopology() []backup.AgentTopology {
	state := d.state()
	summaries := map[string]cluster.NodeSummary{}
	if d.Members != nil {
		for _, node := range d.Members() {
			summaries[node.NodeID] = node
		}
	}
	nodes := make([]backup.AgentTopology, 0, len(state.Members))
	for nodeID, member := range state.Members {
		if member.Status != control.MemberAdmitted {
			continue
		}
		summary := summaries[nodeID]
		nodes = append(nodes, backup.AgentTopology{
			NodeID:         nodeID,
			Hostname:       summary.Hostname,
			Host:           summary.Labels["host"],
			Rack:           summary.Labels["rack"],
			Zone:           summary.Labels["zone"],
			CapacityWeight: 1,
			Admitted:       true,
			Alive:          summary.State == cluster.StateAlive,
		})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeID < nodes[j].NodeID })
	return nodes
}

func topologyDraftRevision(nodes []backup.AgentTopology) int64 {
	type revisionNode struct {
		NodeID         string
		Host           string
		Rack           string
		Zone           string
		CapacityWeight float64
		Admitted       bool
	}
	revisionNodes := make([]revisionNode, 0, len(nodes))
	for _, node := range nodes {
		revisionNodes = append(revisionNodes, revisionNode{
			NodeID: node.NodeID, Host: node.Host, Rack: node.Rack, Zone: node.Zone,
			CapacityWeight: node.CapacityWeight, Admitted: node.Admitted,
		})
	}
	sort.Slice(revisionNodes, func(i, j int) bool { return revisionNodes[i].NodeID < revisionNodes[j].NodeID })
	encoded, _ := json.Marshal(revisionNodes)
	sum := sha256.Sum256(encoded)
	revision := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if revision == 0 {
		return 1
	}
	return revision
}
