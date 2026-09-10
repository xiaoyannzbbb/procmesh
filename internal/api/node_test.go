package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/xiaoyannzbbb/procmesh/internal/auth"
	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/errcode"
	"github.com/xiaoyannzbbb/procmesh/internal/rpc"
	"github.com/xiaoyannzbbb/procmesh/internal/version"
	procmeshv1 "github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1"
	"github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1/procmeshv1connect"
)

type nodeForwarderFunc func(context.Context, Route) (procmeshv1connect.NodeServiceClient, error)

func (f nodeForwarderFunc) Node(ctx context.Context, route Route) (procmeshv1connect.NodeServiceClient, error) {
	return f(ctx, route)
}

type capabilityForwarderFunc func(context.Context, Route, control.CapabilityTransferRequest) (control.CapabilityTransferResponse, error)

func (f capabilityForwarderFunc) PromoteCapability(ctx context.Context, route Route, request control.CapabilityTransferRequest) (control.CapabilityTransferResponse, error) {
	return f(ctx, route, request)
}

type createJoinTokenClientFunc func(context.Context, *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error)

func (f createJoinTokenClientFunc) CreateJoinToken(ctx context.Context, req *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
	return f(ctx, req)
}

func (createJoinTokenClientFunc) ListNodes(context.Context, *connect.Request[procmeshv1.ListNodesRequest]) (*connect.Response[procmeshv1.ListNodesResponse], error) {
	panic("unexpected ListNodes")
}

func (createJoinTokenClientFunc) GetNode(context.Context, *connect.Request[procmeshv1.GetNodeRequest]) (*connect.Response[procmeshv1.GetNodeResponse], error) {
	panic("unexpected GetNode")
}

func (createJoinTokenClientFunc) RevokeJoinToken(context.Context, *connect.Request[procmeshv1.RevokeJoinTokenRequest]) (*connect.Response[procmeshv1.RevokeJoinTokenResponse], error) {
	panic("unexpected RevokeJoinToken")
}

func (createJoinTokenClientFunc) RemoveNode(context.Context, *connect.Request[procmeshv1.RemoveNodeRequest]) (*connect.Response[procmeshv1.RemoveNodeResponse], error) {
	panic("unexpected RemoveNode")
}

func (createJoinTokenClientFunc) PromoteNode(context.Context, *connect.Request[procmeshv1.PromoteNodeRequest]) (*connect.Response[procmeshv1.PromoteNodeResponse], error) {
	panic("unexpected PromoteNode")
}

func (createJoinTokenClientFunc) CheckMembership(context.Context, *connect.Request[procmeshv1.CheckMembershipRequest]) (*connect.Response[procmeshv1.CheckMembershipResponse], error) {
	panic("unexpected CheckMembership")
}

func (createJoinTokenClientFunc) ReconcileMembership(context.Context, *connect.Request[procmeshv1.ReconcileMembershipRequest]) (*connect.Response[procmeshv1.ReconcileMembershipResponse], error) {
	panic("unexpected ReconcileMembership")
}

type reconcileMembershipClientFunc func(context.Context, *connect.Request[procmeshv1.ReconcileMembershipRequest]) (*connect.Response[procmeshv1.ReconcileMembershipResponse], error)

func (reconcileMembershipClientFunc) ListNodes(context.Context, *connect.Request[procmeshv1.ListNodesRequest]) (*connect.Response[procmeshv1.ListNodesResponse], error) {
	panic("unexpected ListNodes")
}

func (reconcileMembershipClientFunc) GetNode(context.Context, *connect.Request[procmeshv1.GetNodeRequest]) (*connect.Response[procmeshv1.GetNodeResponse], error) {
	panic("unexpected GetNode")
}

func (reconcileMembershipClientFunc) CreateJoinToken(context.Context, *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
	panic("unexpected CreateJoinToken")
}

func (reconcileMembershipClientFunc) RevokeJoinToken(context.Context, *connect.Request[procmeshv1.RevokeJoinTokenRequest]) (*connect.Response[procmeshv1.RevokeJoinTokenResponse], error) {
	panic("unexpected RevokeJoinToken")
}

func (reconcileMembershipClientFunc) RemoveNode(context.Context, *connect.Request[procmeshv1.RemoveNodeRequest]) (*connect.Response[procmeshv1.RemoveNodeResponse], error) {
	panic("unexpected RemoveNode")
}

func (reconcileMembershipClientFunc) PromoteNode(context.Context, *connect.Request[procmeshv1.PromoteNodeRequest]) (*connect.Response[procmeshv1.PromoteNodeResponse], error) {
	panic("unexpected PromoteNode")
}

func (reconcileMembershipClientFunc) CheckMembership(context.Context, *connect.Request[procmeshv1.CheckMembershipRequest]) (*connect.Response[procmeshv1.CheckMembershipResponse], error) {
	panic("unexpected CheckMembership")
}

func (f reconcileMembershipClientFunc) ReconcileMembership(ctx context.Context, req *connect.Request[procmeshv1.ReconcileMembershipRequest]) (*connect.Response[procmeshv1.ReconcileMembershipResponse], error) {
	return f(ctx, req)
}

type failingRaftMembershipReader struct{}

func (failingRaftMembershipReader) RaftMembershipView() (control.RaftMembershipView, error) {
	return control.RaftMembershipView{}, errors.New("injected membership failure")
}

type staticRaftMembershipReader struct {
	view control.RaftMembershipView
}

func (r staticRaftMembershipReader) RaftMembershipView() (control.RaftMembershipView, error) {
	return r.view, nil
}

func TestNodeToProto_ProcessRemoteFlags(t *testing.T) {
	got := nodeToProto(cluster.NodeSummary{
		NodeID:              "n1",
		DisableRemoteCreate: true,
		DisableRemoteDelete: true,
	}, nil)
	if !got.GetDisableRemoteCreate() || got.GetDisableRemoteUpdate() || !got.GetDisableRemoteDelete() {
		t.Fatalf("%+v", got)
	}
}

func TestNodeToProto_OSArch(t *testing.T) {
	got := nodeToProto(cluster.NodeSummary{NodeID: "n1", OS: "linux", Arch: "amd64"}, nil)
	if got.GetOs() != "linux" || got.GetArch() != "amd64" {
		t.Fatalf("os/arch %q %q", got.GetOs(), got.GetArch())
	}
	empty := nodeToProto(cluster.NodeSummary{NodeID: "old"}, nil)
	if empty.GetOs() != "" || empty.GetArch() != "" {
		t.Fatalf("missing os/arch must stay empty, got %q %q", empty.GetOs(), empty.GetArch())
	}
}

func TestNodeToProto_WorkloadFreshness(t *testing.T) {
	got := nodeToProto(cluster.NodeSummary{
		NodeID:                     "n1",
		WorkloadFreshness:          "STALE",
		WorkloadLastVerifiedUnixMs: 1_700_000_000_123,
		WorkloadFreshnessReason:    "FETCH_FAILED",
	}, nil)
	if got.GetWorkloadFreshness() != "STALE" ||
		got.GetWorkloadLastVerifiedUnixMs() != 1_700_000_000_123 ||
		got.GetWorkloadFreshnessReason() != "FETCH_FAILED" {
		t.Fatalf("workload freshness = %q/%d/%q", got.GetWorkloadFreshness(), got.GetWorkloadLastVerifiedUnixMs(), got.GetWorkloadFreshnessReason())
	}
}

func TestListNodes_StandaloneLocal(t *testing.T) {
	e := newClusterEnvOpts(t, false, false)
	listed, err := e.node.ListNodes(context.Background(), connect.NewRequest(&procmeshv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Msg.GetNodes()) != 1 || listed.Msg.GetNodes()[0].GetNodeId() != e.nodeID {
		t.Fatalf("standalone %+v", listed.Msg.GetNodes())
	}
	res := listed.Msg.GetNodes()[0].GetResources()
	if res == nil || res.GetCpuPercent() != -1 || res.GetMemoryPercent() != -1 || res.GetDiskPercent() != -1 {
		t.Fatalf("uncollected resources %+v want -1", res)
	}
	if got := listed.Msg.GetNodes()[0]; got.GetRaftRole() != "UNKNOWN" || got.GetRaftRoleFreshness() != "UNKNOWN" {
		t.Fatalf("standalone raft role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}
}

func TestApplyRaftMembershipRoles(t *testing.T) {
	view := control.RaftMembershipView{
		Members: map[string]control.RaftSuffrage{
			"leader":   control.RaftVoter,
			"voter":    control.RaftVoter,
			"nonvoter": control.RaftNonVoter,
		},
		LeaderID:  "leader",
		HasQuorum: true,
	}
	tests := []struct {
		name      string
		nodeID    string
		view      *control.RaftMembershipView
		role      string
		freshness string
	}{
		{name: "leader", nodeID: "leader", view: &view, role: "LEADER", freshness: "LIVE"},
		{name: "voter", nodeID: "voter", view: &view, role: "VOTER", freshness: "LIVE"},
		{name: "nonvoter", nodeID: "nonvoter", view: &view, role: "NON_VOTER", freshness: "LIVE"},
		{name: "not member", nodeID: "gossip-only", view: &view, role: "NOT_MEMBER", freshness: "LIVE"},
		{name: "unknown", nodeID: "leader", view: nil, role: "UNKNOWN", freshness: "UNKNOWN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &procmeshv1.Node{NodeId: tt.nodeID}
			applyRaftMembership(node, tt.view)
			if node.GetRaftRole() != tt.role || node.GetRaftRoleFreshness() != tt.freshness {
				t.Fatalf("role=%q freshness=%q", node.GetRaftRole(), node.GetRaftRoleFreshness())
			}
		})
	}
}

func TestCheckMembershipReportsDriftWithoutRaftAddresses(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	adm := control.Admission{Node: ctrl}
	if err := adm.Admit("seed", ctrl.Advertise(), "AA"); err != nil {
		t.Fatal(err)
	}
	if err := adm.Admit("missing", "missing-raft.internal:18685", "BB"); err != nil {
		t.Fatal(err)
	}
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}}

	resp, err := api.CheckMembership(context.Background(), connect.NewRequest(&procmeshv1.CheckMembershipRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	report := resp.Msg.GetReport()
	if report.GetStatus() != "DRIFTED" || report.GetFreshness() != "LIVE" || len(report.GetIssues()) != 1 {
		t.Fatalf("report=%+v", report)
	}
	issue := report.GetIssues()[0]
	if issue.GetNodeId() != "missing" || issue.GetKind() != "MISSING_MEMBER" || !issue.GetRepairable() {
		t.Fatalf("issue=%+v", issue)
	}
	if strings.Contains(resp.Msg.String(), "missing-raft.internal") {
		t.Fatalf("response leaked Raft address: %s", resp.Msg.String())
	}
}

func TestReconcileMembershipRepairsDriftAndReturnsCleanReport(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	adm := control.Admission{Node: ctrl}
	if err := adm.Admit("seed", ctrl.Advertise(), "AA"); err != nil {
		t.Fatal(err)
	}
	if err := adm.Admit("missing", "missing-raft", "BB"); err != nil {
		t.Fatal(err)
	}
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}}

	resp, err := api.ReconcileMembership(context.Background(), connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-membership-reconcile", Operator: "admin"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetRepaired() != 1 || resp.Msg.GetReport().GetStatus() != "CLEAN" {
		t.Fatalf("response=%+v", resp.Msg)
	}
	if matches, err := ctrl.RaftMemberMatches("missing", "missing-raft"); err != nil || !matches {
		t.Fatalf("membership matches=%v err=%v", matches, err)
	}
}

func TestReconcileMembershipForwardsToLeader(t *testing.T) {
	forwarded := false
	api := &NodeAPI{
		Deps:        ClusterDeps{},
		LocalID:     "follower",
		IsLeader:    func() bool { return false },
		LeaderRoute: func() (Route, error) { return Route{NodeID: "leader", RPC: "leader-rpc"}, nil },
		Forward: nodeForwarderFunc(func(_ context.Context, route Route) (procmeshv1connect.NodeServiceClient, error) {
			if route.NodeID != "leader" {
				t.Fatalf("route=%+v", route)
			}
			return reconcileMembershipClientFunc(func(_ context.Context, req *connect.Request[procmeshv1.ReconcileMembershipRequest]) (*connect.Response[procmeshv1.ReconcileMembershipResponse], error) {
				forwarded = true
				if req.Msg.GetMeta().GetOperationId() != "op-forward-reconcile" || rpc.SourceOf(req.Header()) != "follower" || rpc.TargetOf(req.Header()) != "leader" {
					t.Fatalf("forwarded request meta=%+v header=%v", req.Msg.GetMeta(), req.Header())
				}
				return connect.NewResponse(&procmeshv1.ReconcileMembershipResponse{Report: &procmeshv1.MembershipReport{Status: "CLEAN"}}), nil
			}), nil
		}),
	}

	resp, err := api.ReconcileMembership(context.Background(), connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-forward-reconcile", Operator: "admin"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !forwarded || resp.Msg.GetReport().GetStatus() != "CLEAN" {
		t.Fatalf("forwarded=%v response=%+v", forwarded, resp.Msg)
	}
}

func TestReconcileMembershipAuditsLeaderMutationWithoutAddresses(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	adm := control.Admission{Node: ctrl}
	if err := adm.Admit("seed", ctrl.Advertise(), "AA"); err != nil {
		t.Fatal(err)
	}
	if err := adm.Admit("missing", "secret-raft.internal:18685", "BB"); err != nil {
		t.Fatal(err)
	}
	st := openStoreAt(t, filepath.Join(t.TempDir(), "audit.db"))
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}, Store: st, LocalID: "seed"}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-admin", Username: "admin"})

	_, err := api.ReconcileMembership(ctx, connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-audit-membership", Operator: "admin"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.ListAudit(context.Background(), "cluster:membership", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("events=%+v", events)
	}
	event := events[0]
	if event.Action != "cluster.membership.reconcile" || event.OperationID != "op-audit-membership" ||
		event.Result != "SUCCESS" || event.UserID != "user-admin" || event.SourceAgent != "seed" {
		t.Fatalf("event=%+v", event)
	}
	if strings.Contains(string(event.Metadata), "secret-raft.internal") {
		t.Fatalf("audit leaked Raft address: %s", event.Metadata)
	}
}

func TestReconcileMembershipRequiresOperationID(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}}

	_, err := api.ReconcileMembership(context.Background(), connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{}))
	code, detail := connectDetail(t, err)
	if code != connect.CodeInvalidArgument || detail != "INVALID" {
		t.Fatalf("code=%v detail=%q err=%v", code, detail, err)
	}
}

func TestReconcileMembershipAuditsBlockedWithoutRemovingUnexpectedMember(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	if err := ctrl.AddNonvoter("orphan", "secret-orphan-raft"); err != nil {
		t.Fatal(err)
	}
	st := openStoreAt(t, filepath.Join(t.TempDir(), "audit.db"))
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}, Store: st, LocalID: "seed"}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-admin", Username: "admin"})

	resp, err := api.ReconcileMembership(ctx, connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-blocked-membership", Operator: "admin"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetReport().GetStatus() != "BLOCKED" {
		t.Fatalf("report=%+v", resp.Msg.GetReport())
	}
	if matches, err := ctrl.RaftMemberMatches("orphan", "secret-orphan-raft"); err != nil || !matches {
		t.Fatalf("unexpected member changed: matches=%v err=%v", matches, err)
	}
	events, err := st.ListAudit(context.Background(), "cluster:membership", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Result != "BLOCKED" {
		t.Fatalf("events=%+v", events)
	}
	if strings.Contains(string(events[0].Metadata), "secret-orphan-raft") {
		t.Fatalf("audit leaked Raft address: %s", events[0].Metadata)
	}
}

func TestReconcileMembershipAuditsPartialFailureAndResolvedCount(t *testing.T) {
	ctrl := startTestRaft(t, "seed")
	adm := control.Admission{Node: ctrl}
	if err := adm.Admit("seed", ctrl.Advertise(), "AA"); err != nil {
		t.Fatal(err)
	}
	if err := adm.Admit("a-conflict", ctrl.Advertise(), "BB"); err != nil {
		t.Fatal(err)
	}
	if err := adm.Admit("z-repairable", "z-repairable-raft", "CC"); err != nil {
		t.Fatal(err)
	}
	st := openStoreAt(t, filepath.Join(t.TempDir(), "audit.db"))
	api := &NodeAPI{Deps: ClusterDeps{Control: ctrl}, Store: st, LocalID: "seed"}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-admin", Username: "admin"})

	_, err := api.ReconcileMembership(ctx, connect.NewRequest(&procmeshv1.ReconcileMembershipRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-partial-membership", Operator: "admin"},
	}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("code=%v err=%v", connect.CodeOf(err), err)
	}
	events, err := st.ListAudit(context.Background(), "cluster:membership", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Result != "FAILED" {
		t.Fatalf("events=%+v", events)
	}
	metadata := string(events[0].Metadata)
	if !strings.Contains(metadata, `"repaired":1`) || !strings.Contains(metadata, `"status":"DRIFTED"`) {
		t.Fatalf("metadata=%s", metadata)
	}
}

func TestApplyRaftMembershipNoQuorumNeverShowsLeader(t *testing.T) {
	view := control.RaftMembershipView{
		Members:   map[string]control.RaftSuffrage{"old-leader": control.RaftVoter},
		LeaderID:  "old-leader",
		HasQuorum: false,
	}
	node := &procmeshv1.Node{NodeId: "old-leader"}
	applyRaftMembership(node, &view)
	if node.GetRaftRole() != "VOTER" || node.GetRaftRoleFreshness() != "STALE" {
		t.Fatalf("role=%q freshness=%q", node.GetRaftRole(), node.GetRaftRoleFreshness())
	}
}

func TestMembershipReportNoQuorumNeverShowsLeader(t *testing.T) {
	report := membershipReportToProto(control.MembershipReport{
		Status:    control.MembershipClean,
		HasQuorum: false,
	}, true, time.Unix(1_700_000_000, 0))
	if report.GetFreshness() != "STALE" || report.GetHasQuorum() || report.GetLeader() {
		t.Fatalf("report=%+v", report)
	}
}

func TestListAndGetNodesUseSameLiveRaftMembership(t *testing.T) {
	ctrl := startTestRaft(t, "visible")
	api := &NodeAPI{Deps: ClusterDeps{
		Control: ctrl,
		Mesh: &staticMesh{members: []cluster.NodeSummary{{
			NodeID: "visible", Hostname: "visible-host", State: cluster.StateAlive,
		}}},
	}}

	listed, err := api.ListNodes(context.Background(), connect.NewRequest(&procmeshv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	got := listed.Msg.GetNodes()[0]
	if got.GetRaftRole() != "LEADER" || got.GetRaftRoleFreshness() != "LIVE" {
		t.Fatalf("list role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}
	detail, err := api.GetNode(context.Background(), connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "visible"}))
	if err != nil {
		t.Fatal(err)
	}
	got = detail.Msg.GetNode()
	if got.GetRaftRole() != "LEADER" || got.GetRaftRoleFreshness() != "LIVE" {
		t.Fatalf("get role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}
}

func TestListAndGetNodesRaftReadFailureFallsBackToUnknown(t *testing.T) {
	api := &NodeAPI{Deps: ClusterDeps{
		RaftMembership: failingRaftMembershipReader{},
		Mesh: &staticMesh{members: []cluster.NodeSummary{{
			NodeID: "visible", Hostname: "visible-host", State: cluster.StateAlive,
		}}},
	}}

	listed, err := api.ListNodes(context.Background(), connect.NewRequest(&procmeshv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	got := listed.Msg.GetNodes()[0]
	if got.GetRaftRole() != "UNKNOWN" || got.GetRaftRoleFreshness() != "UNKNOWN" {
		t.Fatalf("list role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}
	detail, err := api.GetNode(context.Background(), connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "visible"}))
	if err != nil {
		t.Fatal(err)
	}
	got = detail.Msg.GetNode()
	if got.GetRaftRole() != "UNKNOWN" || got.GetRaftRoleFreshness() != "UNKNOWN" {
		t.Fatalf("get role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}
}

func TestGetNode_ByIDAndHostname(t *testing.T) {
	ctx := context.Background()
	e := newClusterEnv(t)
	byID, err := e.node.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: e.nodeID}))
	if err != nil {
		t.Fatal(err)
	}
	if byID.Msg.GetNode().GetNodeId() != e.nodeID || byID.Msg.GetNode().GetHostname() != "seed-host" {
		t.Fatalf("by id %+v", byID.Msg.GetNode())
	}
	byHost, err := e.node.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "seed-host"}))
	if err != nil {
		t.Fatal(err)
	}
	if byHost.Msg.GetNode().GetNodeId() != e.nodeID {
		t.Fatalf("by hostname %+v", byHost.Msg.GetNode())
	}
}

func TestGetNode_KeepsHistoryPause(t *testing.T) {
	ctx := context.Background()
	e := newClusterEnv(t)
	e.local.Resources = cluster.ResourceSummary{
		CPUPercent:          10,
		MemoryPercent:       20,
		DiskPercent:         93,
		HistoryWritesPaused: true,
		HistoryPausePercent: 93,
	}
	e.mesh.setMembers([]cluster.NodeSummary{e.local})

	got, err := e.node.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: e.nodeID}))
	if err != nil {
		t.Fatal(err)
	}
	resources := got.Msg.GetNode().GetResources()
	if !resources.GetHistoryWritesPaused() || resources.GetHistoryPausePercent() != 93 {
		t.Fatalf("history pause resources = %+v", resources)
	}
}

func TestGetNode_NotFound(t *testing.T) {
	e := newClusterEnv(t)
	_, err := e.node.GetNode(context.Background(), connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "missing"}))
	code, detail := connectDetail(t, err)
	if code != connect.CodeNotFound || detail != "NOT_FOUND" {
		t.Fatalf("code=%v detail=%s err=%v", code, detail, err)
	}
}

func TestCreateJoinToken_JoinerDenied(t *testing.T) {
	ctx := context.Background()
	seed := newClusterEnv(t)
	seed.init(t)
	tok, err := seed.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok", Operator: "t"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	joiner := newClusterEnv(t)
	if _, err := joiner.cluster.RequestJoin(ctx, connect.NewRequest(&procmeshv1.RequestJoinRequest{
		Meta:       &procmeshv1.MutationMeta{OperationId: "op-rjoin", Operator: "t"},
		SeedServer: seed.url,
		Token:      tok.Msg.GetToken(),
	})); err != nil {
		t.Fatal(err)
	}
	_, err = joiner.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok-joiner", Operator: "t"},
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodePermissionDenied || detail != "DENIED" {
		t.Fatalf("joiner token code=%v detail=%s err=%v", code, detail, err)
	}
}

func TestCreateJoinToken_NoCAKey(t *testing.T) {
	ctx := context.Background()
	e := newClusterEnv(t)
	e.init(t)
	if err := os.Remove(filepath.Join(e.dir, "ca.key")); err != nil {
		t.Fatal(err)
	}
	_, err := e.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok", Operator: "t"},
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodePermissionDenied || detail != "DENIED" {
		t.Fatalf("no ca.key code=%v detail=%s err=%v", code, detail, err)
	}
}

func TestCreateJoinToken_MissingOperationID(t *testing.T) {
	e := newClusterEnv(t)
	e.init(t)
	_, err := e.node.CreateJoinToken(context.Background(), connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{Operator: "t"},
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodeInvalidArgument || detail != "INVALID" {
		t.Fatalf("code=%v detail=%s err=%v", code, detail, err)
	}
}

func TestCreateJoinToken_FollowerForwardsRequestAndIdentity(t *testing.T) {
	want := &procmeshv1.CreateJoinTokenResponse{TokenId: "token-1", Token: "pmj_secret", ExpiresUnix: 123, Uses: 1}
	var gotRoute Route
	var gotReq *connect.Request[procmeshv1.CreateJoinTokenRequest]
	api := &NodeAPI{
		Deps:     ClusterDeps{Dir: t.TempDir()},
		LocalID:  "follower",
		IsLeader: func() bool { return false },
		LeaderRoute: func() (Route, error) {
			return Route{NodeID: "leader", RPC: "leader:18683"}, nil
		},
		Forward: nodeForwarderFunc(func(_ context.Context, route Route) (procmeshv1connect.NodeServiceClient, error) {
			gotRoute = route
			return createJoinTokenClientFunc(func(_ context.Context, req *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
				gotReq = req
				return connect.NewResponse(want), nil
			}), nil
		}),
	}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-1", SessionID: "session-1"})
	req := connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta:       &procmeshv1.MutationMeta{OperationId: "op-forward", Operator: "admin"},
		TtlSeconds: 90,
		Uses:       2,
	})
	req.Header().Set("Authorization", "Bearer browser-secret")
	req.Header().Set("Cookie", "procmesh_session=browser-session")

	got, err := api.CreateJoinToken(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Msg.GetTokenId() != want.GetTokenId() || got.Msg.GetToken() != want.GetToken() {
		t.Fatalf("response=%+v", got.Msg)
	}
	if gotRoute.NodeID != "leader" || gotRoute.RPC != "leader:18683" {
		t.Fatalf("route=%+v", gotRoute)
	}
	if gotReq == nil || gotReq.Msg.GetMeta().GetOperationId() != "op-forward" || gotReq.Msg.GetTtlSeconds() != 90 || gotReq.Msg.GetUses() != 2 {
		t.Fatalf("forwarded request=%+v", gotReq)
	}
	h := gotReq.Header()
	if rpc.SourceOf(h) != "follower" || rpc.TargetOf(h) != "leader" || rpc.UserIDOf(h) != "user-1" || rpc.SessionIDOf(h) != "session-1" {
		t.Fatalf("hop headers=%v", h)
	}
	if h.Get("Authorization") != "" || h.Get("Cookie") != "" {
		t.Fatalf("browser credentials leaked: authorization=%q cookie=%q", h.Get("Authorization"), h.Get("Cookie"))
	}
}

func TestCreateJoinToken_FollowerErrorsAreClassified(t *testing.T) {
	tests := []struct {
		name    string
		route   func() (Route, error)
		forward NodeForwarder
		want    errcode.Code
	}{
		{name: "no leader", route: func() (Route, error) { return Route{}, errors.New("none") }, want: errcode.UNAVAILABLE},
		{name: "dial failure", route: func() (Route, error) { return Route{NodeID: "leader", RPC: "leader:18683"}, nil }, forward: nodeForwarderFunc(func(context.Context, Route) (procmeshv1connect.NodeServiceClient, error) {
			return nil, errors.New("dial refused")
		}), want: errcode.UNAVAILABLE},
		{name: "call failure before dispatch", route: func() (Route, error) { return Route{NodeID: "leader", RPC: "leader:18683"}, nil }, forward: nodeForwarderFunc(func(context.Context, Route) (procmeshv1connect.NodeServiceClient, error) {
			return createJoinTokenClientFunc(func(context.Context, *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
				return nil, errors.New("connection refused")
			}), nil
		}), want: errcode.UNAVAILABLE},
		{name: "uncertain eof", route: func() (Route, error) { return Route{NodeID: "leader", RPC: "leader:18683"}, nil }, forward: nodeForwarderFunc(func(context.Context, Route) (procmeshv1connect.NodeServiceClient, error) {
			return createJoinTokenClientFunc(func(ctx context.Context, _ *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
				trace := httptrace.ContextClientTrace(ctx)
				if trace != nil && trace.WroteRequest != nil {
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
				return nil, errors.New("unexpected EOF")
			}), nil
		}), want: errcode.TIMEOUT},
		{name: "structured business error", route: func() (Route, error) { return Route{NodeID: "leader", RPC: "leader:18683"}, nil }, forward: nodeForwarderFunc(func(context.Context, Route) (procmeshv1connect.NodeServiceClient, error) {
			return createJoinTokenClientFunc(func(context.Context, *connect.Request[procmeshv1.CreateJoinTokenRequest]) (*connect.Response[procmeshv1.CreateJoinTokenResponse], error) {
				return nil, ToConnect(errcode.E(errcode.DENIED, "rejected"))
			}), nil
		}), want: errcode.DENIED},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &NodeAPI{Deps: ClusterDeps{Dir: t.TempDir()}, LocalID: "follower", IsLeader: func() bool { return false }, LeaderRoute: tt.route, Forward: tt.forward}
			_, err := api.CreateJoinToken(context.Background(), connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{Meta: &procmeshv1.MutationMeta{OperationId: "op", Operator: "admin"}}))
			_, detail := connectDetail(t, err)
			if detail != string(tt.want) {
				t.Fatalf("detail=%q want=%q err=%v", detail, tt.want, err)
			}
		})
	}
}

func TestCreateJoinToken_OwnerRechecksNodeManage(t *testing.T) {
	svc := newTestAuthService(t)
	putViewerUser(t, svc)
	sessionID, _, userID, _, err := svc.Login("viewer", testAdminPass)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := control.Init(dir, "leader", "admin", time.Now()); err != nil {
		t.Fatal(err)
	}
	path, handler := procmeshv1connect.NewNodeServiceHandler(&NodeAPI{
		Deps: ClusterDeps{Dir: dir}, Auth: svc, LocalOnly: true, LocalID: "leader",
	}, connect.WithInterceptors(OwnerAuthInterceptor(svc, "leader")))
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := procmeshv1connect.NewNodeServiceClient(server.Client(), server.URL)
	req := connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{Meta: &procmeshv1.MutationMeta{OperationId: "op-owner-check", Operator: "viewer"}})
	rpc.SetUserID(req.Header(), userID)
	rpc.SetSessionID(req.Header(), sessionID)
	_, err = client.CreateJoinToken(context.Background(), req)
	code, detail := connectDetail(t, err)
	if code != connect.CodePermissionDenied || detail != string(errcode.DENIED) {
		t.Fatalf("code=%v detail=%q err=%v", code, detail, err)
	}
}

type nodePromotionFixture struct {
	now     time.Time
	dir     string
	control *control.Node
}

func newNodePromotionFixture(t *testing.T) *nodePromotionFixture {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	dir := t.TempDir()
	bundle, err := control.NewBundle("cluster", "leader", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.WriteBundle(dir, bundle); err != nil {
		t.Fatal(err)
	}
	ctrl := startTestRaft(t, "leader")
	apply := func(typ string, body any) {
		t.Helper()
		command, encodeErr := control.EncodeCommand(typ, body)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		if applyErr := ctrl.Apply(command, 5*time.Second); applyErr != nil {
			t.Fatal(applyErr)
		}
	}
	apply(control.CmdBootstrap, control.BootstrapBody{ClusterID: "cluster", AdminUser: "admin", PasswordHash: "hash", AdminUserID: "admin", NowUnix: now.Unix()})
	leaderSerial, _ := control.CertSerial(bundle.AgentCertPEM)
	csr, _, err := control.NewCSR("cluster", "target")
	if err != nil {
		t.Fatal(err)
	}
	targetCert, err := control.SignCSR(bundle.CACertPEM, bundle.CAKeyPEM, csr, "cluster", "target", now)
	if err != nil {
		t.Fatal(err)
	}
	targetSerial, _ := control.CertSerial(targetCert)
	apply(control.CmdMemberPut, control.MemberPutBody{NodeID: "leader", RaftAddr: ctrl.Advertise(), CertSerial: leaderSerial, Status: control.MemberAdmitted})
	apply(control.CmdMemberPut, control.MemberPutBody{NodeID: "target", RaftAddr: "target-raft", CertSerial: targetSerial, Status: control.MemberAdmitted})
	if err := ctrl.AddNonvoter("target", "target-raft"); err != nil {
		t.Fatal(err)
	}
	return &nodePromotionFixture{now: now, dir: dir, control: ctrl}
}

func (f *nodePromotionFixture) api(capability CapabilityForwarder) *NodeAPI {
	return &NodeAPI{
		Deps: ClusterDeps{
			Dir: f.dir, Control: f.control, NodeID: "leader", Now: func() time.Time { return f.now },
			Mesh: &staticMesh{members: []cluster.NodeSummary{{NodeID: "target", State: cluster.StateAlive, RPCAddress: "target:18683"}}},
		},
		LocalID:    "leader",
		Capability: capability,
	}
}

func TestPromoteNode_TransferFailureKeepsNonvoter(t *testing.T) {
	fixture := newNodePromotionFixture(t)
	api := fixture.api(capabilityForwarderFunc(func(context.Context, Route, control.CapabilityTransferRequest) (control.CapabilityTransferResponse, error) {
		return control.CapabilityTransferResponse{}, errcode.E(errcode.UNAVAILABLE, "install failed")
	}))
	_, err := api.PromoteNode(context.Background(), connect.NewRequest(&procmeshv1.PromoteNodeRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-promote", Operator: "admin"}, NodeId: "target",
	}))
	if !errcode.Is(err, errcode.UNAVAILABLE) && connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("promote err=%v", err)
	}
	membership, err := fixture.control.RaftMembershipView()
	if err != nil {
		t.Fatal(err)
	}
	if membership.Members["target"] != control.RaftNonVoter {
		t.Fatalf("target role=%q", membership.Members["target"])
	}
	if fixture.control.View().AdmissionCapability.Nodes["target"].Status != control.CapabilityPrepared {
		t.Fatalf("target capability=%+v", fixture.control.View().AdmissionCapability.Nodes["target"])
	}
}

func TestPromoteNode_RemoveDuringTransferDoesNotAddVoter(t *testing.T) {
	fixture := newNodePromotionFixture(t)
	ctrl := fixture.control
	api := fixture.api(capabilityForwarderFunc(func(ctx context.Context, _ Route, request control.CapabilityTransferRequest) (control.CapabilityTransferResponse, error) {
		cmd, encodeErr := control.EncodeCommand(control.CmdMemberRemove, control.MemberRemoveBody{NodeID: "target"})
		if encodeErr != nil {
			return control.CapabilityTransferResponse{}, encodeErr
		}
		if applyErr := ctrl.Apply(cmd, 5*time.Second); applyErr != nil {
			return control.CapabilityTransferResponse{}, applyErr
		}
		if removeErr := ctrl.RemoveServer("target"); removeErr != nil {
			return control.CapabilityTransferResponse{}, removeErr
		}
		proof, signErr := control.SignCapabilityProof(request.CAKeyPEM, control.CapabilityChallenge(request.Prepare))
		return control.CapabilityTransferResponse{Proof: proof}, signErr
	}))
	_, err := api.PromoteNode(context.Background(), connect.NewRequest(&procmeshv1.PromoteNodeRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-promote-revoke", Operator: "admin"}, NodeId: "target",
	}))
	if err == nil {
		t.Fatal("promote after concurrent remove succeeded")
	}
	view := ctrl.View()
	member, ok := view.Member("target")
	if !ok || member.Status != control.MemberRevoked {
		t.Fatalf("member=%+v ok=%v", member, ok)
	}
	if view.AdmissionCapability.Nodes["target"].Status == control.CapabilityReady {
		t.Fatalf("revoked node marked READY: %+v", view.AdmissionCapability.Nodes["target"])
	}
	membership, err := ctrl.RaftMembershipView()
	if err != nil {
		t.Fatal(err)
	}
	if membership.Members["target"] == control.RaftVoter {
		t.Fatalf("revoked node became voter: %+v", membership.Members)
	}
}

func TestRemoveNodeWaitsForInFlightPromote(t *testing.T) {
	fixture := newNodePromotionFixture(t)
	ctrl := fixture.control
	started := make(chan struct{})
	release := make(chan struct{})
	api := fixture.api(capabilityForwarderFunc(func(ctx context.Context, _ Route, request control.CapabilityTransferRequest) (control.CapabilityTransferResponse, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return control.CapabilityTransferResponse{}, ctx.Err()
		}
		return control.CapabilityTransferResponse{}, errcode.E(errcode.UNAVAILABLE, "install failed")
	}))
	promoteDone := make(chan error, 1)
	go func() {
		_, promoteErr := api.PromoteNode(context.Background(), connect.NewRequest(&procmeshv1.PromoteNodeRequest{
			Meta: &procmeshv1.MutationMeta{OperationId: "op-promote-lock", Operator: "admin"}, NodeId: "target",
		}))
		promoteDone <- promoteErr
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("promote did not start transfer")
	}
	removeDone := make(chan error, 1)
	go func() {
		_, removeErr := api.RemoveNode(context.Background(), connect.NewRequest(&procmeshv1.RemoveNodeRequest{
			Meta: &procmeshv1.MutationMeta{OperationId: "op-rm-lock", Operator: "admin"}, NodeId: "target",
		}))
		removeDone <- removeErr
	}()
	select {
	case err := <-removeDone:
		t.Fatalf("remove completed during in-flight promote: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-promoteDone; err == nil {
		t.Fatal("promote succeeded after blocked transfer")
	}
	if err := <-removeDone; err != nil {
		t.Fatalf("remove err=%v", err)
	}
	view := ctrl.View()
	member, ok := view.Member("target")
	if !ok || member.Status != control.MemberRevoked {
		t.Fatalf("member=%+v ok=%v", member, ok)
	}
}

func TestCreateJoinToken_UsesRaftNotFile(t *testing.T) {
	ctx := context.Background()
	raftNode := startTestRaft(t, "seed")
	e := newClusterEnvFull(t, clusterEnvCfg{withMesh: true, control: raftNode})
	e.init(t)
	tok, err := e.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok-raft", Operator: "t"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Msg.GetToken(), "pmj_") || tok.Msg.GetTokenId() == "" {
		t.Fatalf("token %+v", tok.Msg)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "tokens.json")); !os.IsNotExist(err) {
		t.Fatal("tokens.json must not be written")
	}
	if _, ok := raftNode.View().JoinTokens[tok.Msg.GetTokenId()]; !ok {
		t.Fatal("token missing from raft")
	}
	if _, err := e.node.RevokeJoinToken(ctx, connect.NewRequest(&procmeshv1.RevokeJoinTokenRequest{
		Meta:    &procmeshv1.MutationMeta{OperationId: "op-rev-raft", Operator: "t"},
		TokenId: tok.Msg.GetTokenId(),
	})); err != nil {
		t.Fatal(err)
	}
	if !raftNode.View().JoinTokens[tok.Msg.GetTokenId()].Revoked {
		t.Fatal("expected raft token revoked")
	}
}

func TestRevokeJoinToken(t *testing.T) {
	ctx := context.Background()
	e := newClusterEnv(t)
	e.init(t)
	tok, err := e.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok", Operator: "t"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.node.RevokeJoinToken(ctx, connect.NewRequest(&procmeshv1.RevokeJoinTokenRequest{
		Meta:    &procmeshv1.MutationMeta{OperationId: "op-rev", Operator: "t"},
		TokenId: tok.Msg.GetTokenId(),
	})); err != nil {
		t.Fatal(err)
	}
	csr, _, err := control.NewCSR("join", "n1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.cluster.Join(ctx, connect.NewRequest(&procmeshv1.JoinClusterRequest{
		Meta:            &procmeshv1.MutationMeta{OperationId: "op-join", Operator: "t"},
		Token:           tok.Msg.GetToken(),
		NodeId:          "n1",
		BootId:          "b1",
		ProtocolVersion: int32(version.Protocol),
		CsrPem:          csr,
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodePermissionDenied || detail != "DENIED" {
		t.Fatalf("revoked join code=%v detail=%s err=%v", code, detail, err)
	}
}

func TestCluster_DegradedWritesListOK(t *testing.T) {
	ctx := context.Background()
	e := newClusterEnvOpts(t, true, true)
	_, err := e.cluster.Init(ctx, connect.NewRequest(&procmeshv1.InitClusterRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-init", Operator: "t"},
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "DEGRADED" {
		t.Fatalf("init code=%v detail=%s err=%v", code, detail, err)
	}
	_, err = e.node.CreateJoinToken(ctx, connect.NewRequest(&procmeshv1.CreateJoinTokenRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-tok", Operator: "t"},
	}))
	code, detail = connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "DEGRADED" {
		t.Fatalf("token code=%v detail=%s err=%v", code, detail, err)
	}
	_, err = e.node.RevokeJoinToken(ctx, connect.NewRequest(&procmeshv1.RevokeJoinTokenRequest{
		Meta:    &procmeshv1.MutationMeta{OperationId: "op-rev", Operator: "t"},
		TokenId: "x",
	}))
	code, detail = connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "DEGRADED" {
		t.Fatalf("revoke code=%v detail=%s err=%v", code, detail, err)
	}
	_, err = e.cluster.Join(ctx, connect.NewRequest(&procmeshv1.JoinClusterRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-join", Operator: "t"},
	}))
	code, detail = connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "DEGRADED" {
		t.Fatalf("join code=%v detail=%s err=%v", code, detail, err)
	}
	_, err = e.cluster.RequestJoin(ctx, connect.NewRequest(&procmeshv1.RequestJoinRequest{
		Meta:       &procmeshv1.MutationMeta{OperationId: "op-rjoin", Operator: "t"},
		SeedServer: "http://127.0.0.1:9",
		Token:      "pmj_x",
	}))
	code, detail = connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "DEGRADED" {
		t.Fatalf("request-join code=%v detail=%s err=%v", code, detail, err)
	}
	if _, err := e.node.ListNodes(ctx, connect.NewRequest(&procmeshv1.ListNodesRequest{})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.node.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: e.nodeID})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cluster.Overview(ctx, connect.NewRequest(&procmeshv1.ClusterOverviewRequest{})); err != nil {
		t.Fatal(err)
	}
}

func TestOverview_Counts(t *testing.T) {
	e := newClusterEnv(t)
	inited := e.init(t)
	e.mesh.setMembers([]cluster.NodeSummary{
		e.local,
		{NodeID: "other", State: cluster.StateFailed, ProtocolVersion: 1},
	})
	ov, err := e.cluster.Overview(context.Background(), connect.NewRequest(&procmeshv1.ClusterOverviewRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if ov.Msg.GetClusterId() != inited.GetClusterId() {
		t.Fatalf("cluster_id=%q", ov.Msg.GetClusterId())
	}
	if ov.Msg.GetMembers() != 2 || ov.Msg.GetAlive() != 1 {
		t.Fatalf("overview %+v", ov.Msg)
	}
}

func TestListNodes_ZeroClusterUsesLocalIfProvided(t *testing.T) {
	m, st, _ := newTestManager(t)
	ctx := context.Background()
	nodeID, err := st.GetOrCreateNodeID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Options{
		Mgr:   m,
		Store: st,
		Cluster: ClusterDeps{
			Local: func() cluster.NodeSummary {
				return cluster.NodeSummary{NodeID: nodeID, Hostname: "solo", State: cluster.StateAlive}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Engine)
	t.Cleanup(hs.Close)
	n := procmeshv1connect.NewNodeServiceClient(hs.Client(), hs.URL)
	listed, err := n.ListNodes(ctx, connect.NewRequest(&procmeshv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Msg.GetNodes()) != 1 || listed.Msg.GetNodes()[0].GetNodeId() != nodeID {
		t.Fatalf("%+v", listed.Msg.GetNodes())
	}
	c := procmeshv1connect.NewClusterServiceClient(hs.Client(), hs.URL)
	_, err = c.Join(ctx, connect.NewRequest(&procmeshv1.JoinClusterRequest{
		Meta: &procmeshv1.MutationMeta{OperationId: "op-join", Operator: "t"},
	}))
	code, detail := connectDetail(t, err)
	if code != connect.CodeUnavailable || detail != "UNAVAILABLE" {
		t.Fatalf("join code=%v detail=%s err=%v", code, detail, err)
	}
	if !strings.Contains(err.Error(), "cluster not configured") {
		t.Fatalf("want cluster not configured: %v", err)
	}
}

func TestNodeAPI_FiltersByAgentGroup(t *testing.T) {
	// 两节点摘要 + 一组只含 node-fin
	// finance operator principal
	// ListNodes 只能看到 node-fin
	// GetNode(node-ads) DENIED 或 NOT_FOUND（锁定：DENIED，避免探测）
	_, svc := newBootstrappedAuth(t)
	now := time.Unix(1_700_000_000, 0)
	applyAuthCmd(t, svc, control.CmdMemberPut, control.MemberPutBody{NodeID: "node-fin"})
	applyAuthCmd(t, svc, control.CmdMemberPut, control.MemberPutBody{NodeID: "node-ads"})
	applyAuthCmd(t, svc, control.CmdGroupPut, control.GroupPutBody{GroupID: "g-fin", Name: "finance", NowUnix: now.Unix()})
	applyAuthCmd(t, svc, control.CmdGroupMemberAdd, control.GroupMemberBody{GroupID: "g-fin", NodeID: "node-fin"})
	applyAuthCmd(t, svc, control.CmdUserPut, control.UserPutBody{
		ID: "u-fin", Username: "finop", PasswordHash: testAdminHash(t),
	})
	applyAuthCmd(t, svc, control.CmdBindPut, control.BindPutBody{
		UserID: "u-fin", RoleID: "operator", Scope: control.ScopeAgentGroup, ScopeID: "g-fin",
	})

	api := &NodeAPI{
		Deps: ClusterDeps{
			Mesh: &staticMesh{members: []cluster.NodeSummary{
				{
					NodeID: "node-fin", Hostname: "fin-host",
					Processes: []cluster.ProcessSummary{{
						ProcessID: "p-web", Name: "web", Group: "finance",
					}},
				},
				{NodeID: "node-ads", Hostname: "ads-host"},
			}},
			RaftMembership: staticRaftMembershipReader{view: control.RaftMembershipView{
				Members: map[string]control.RaftSuffrage{
					"node-fin": control.RaftNonVoter,
					"node-ads": control.RaftVoter,
				},
				LeaderID:  "node-ads",
				HasQuorum: true,
			}},
		},
		Auth: svc,
	}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "u-fin", Username: "finop"})

	listed, err := api.ListNodes(ctx, connect.NewRequest(&procmeshv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Msg.GetNodes()) != 1 || listed.Msg.GetNodes()[0].GetNodeId() != "node-fin" {
		t.Fatalf("list %+v", listed.Msg.GetNodes())
	}
	got := listed.Msg.GetNodes()[0]
	if len(got.GetAgentGroupIds()) != 1 || got.GetAgentGroupIds()[0] != "g-fin" {
		t.Fatalf("agent_group_ids %+v", got.GetAgentGroupIds())
	}
	if len(got.GetProcesses()) != 1 || got.GetProcesses()[0].GetProcessId() != "p-web" || got.GetProcesses()[0].GetGroup() != "finance" {
		t.Fatalf("process summary %+v", got.GetProcesses())
	}
	if got.GetRaftRole() != "NON_VOTER" || got.GetRaftRoleFreshness() != "LIVE" {
		t.Fatalf("raft role=%q freshness=%q", got.GetRaftRole(), got.GetRaftRoleFreshness())
	}

	_, err = api.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "node-ads"}))
	assertDenied(t, err)

	gotNode, err := api.GetNode(ctx, connect.NewRequest(&procmeshv1.GetNodeRequest{IdOrHostname: "node-fin"}))
	if err != nil {
		t.Fatal(err)
	}
	if gotNode.Msg.GetNode().GetNodeId() != "node-fin" {
		t.Fatalf("get %+v", gotNode.Msg.GetNode())
	}
	if gotNode.Msg.GetNode().GetRaftRole() != "NON_VOTER" {
		t.Fatalf("get raft role=%q", gotNode.Msg.GetNode().GetRaftRole())
	}
}
