package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/xiaoyannzbbb/procmesh/internal/auth"
	"github.com/xiaoyannzbbb/procmesh/internal/backup"
	"github.com/xiaoyannzbbb/procmesh/internal/batch"
	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/errcode"
	"github.com/xiaoyannzbbb/procmesh/internal/localhttp"
	"github.com/xiaoyannzbbb/procmesh/internal/logmgr"
	"github.com/xiaoyannzbbb/procmesh/internal/metrics"
	"github.com/xiaoyannzbbb/procmesh/internal/process"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
	"github.com/xiaoyannzbbb/procmesh/internal/update"
	"github.com/xiaoyannzbbb/procmesh/internal/web"
	"github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1/procmeshv1connect"
)

func init() {
	gin.SetMode(gin.ReleaseMode)
}

type Server struct {
	Engine *gin.Engine
	HTTP   *http.Server

	opts            Options
	rpcForwardTotal *atomic.Uint64
}

type Options struct {
	Addr                string
	Logger              *slog.Logger
	Mgr                 *process.Manager
	Logs                *logmgr.Manager
	Store               RevisionStore // 可为 *store.Store；nil 时 Config.Diff 不可用
	Cluster             ClusterDeps   // 零值 = 未接线；Init/Join → UNAVAILABLE
	Auth                *auth.Service // nil = 不鉴权（单测）
	Degraded            bool
	Ready               func() error
	AdmissionReady      func() error
	Started             time.Time
	LocalOnly           bool
	LocalID             string
	Router              *Router
	Forward             Forwarder
	LoginLeaderRoute    func() (Route, error)
	HasQuorum           func() bool
	RPCHealthy          func() bool
	GossipHealthy       func() bool
	CertExpires         func() int64
	CAExpires           func() int64
	Members             func() []cluster.NodeSummary
	Metrics             *metrics.Collector
	Batch               *batch.Engine
	Backup              *backup.Engine
	BackupDispatch      func(backup.FrozenRun)
	ReplicationDispatch func(backup.FrozenReplicationRun)
	Process             ProcessRemotePolicy
	Update              LatestChecker
	UpdateLocal         LocalInfoProvider
	UpdateEngine        *update.Engine
}

func NewServer(opts Options) (*Server, error) {
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:0"
	}
	if opts.Started.IsZero() {
		opts.Started = time.Now()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.Cluster.RPCHealthy == nil {
		opts.Cluster.RPCHealthy = opts.RPCHealthy
	}
	if opts.Cluster.GossipHealthy == nil {
		opts.Cluster.GossipHealthy = opts.GossipHealthy
	}
	if opts.Cluster.CertExpires == nil {
		opts.Cluster.CertExpires = opts.CertExpires
	}
	if opts.Cluster.CAExpires == nil {
		opts.Cluster.CAExpires = opts.CAExpires
	}

	rpcForwardTotal := &atomic.Uint64{}
	var loginForward LoginForwarder
	if candidate, ok := opts.Forward.(LoginForwarder); ok {
		loginForward = candidate
	}
	opts.Forward = wrapForwarder(opts.Forward, rpcForwardTotal)
	var userForward UserForwarder
	if candidate, ok := opts.Forward.(UserForwarder); ok {
		userForward = candidate
	}
	var nodeForward NodeForwarder
	if candidate, ok := opts.Forward.(NodeForwarder); ok {
		nodeForward = candidate
	}
	var capabilityForward CapabilityForwarder
	if candidate, ok := opts.Forward.(CapabilityForwarder); ok {
		capabilityForward = candidate
	}

	engine := gin.New()
	engine.Use(accessLog(opts.Logger))
	s := &Server{
		Engine:          engine,
		HTTP:            &http.Server{Addr: opts.Addr, Handler: engine},
		opts:            opts,
		rpcForwardTotal: rpcForwardTotal,
	}

	engine.GET("/healthz", s.healthz)
	engine.GET("/readyz", s.readyz)
	engine.GET("/metrics", s.metrics)

	degraded := s.isDegraded
	intercept := connect.WithInterceptors(AuthInterceptor(opts.Auth, s.clusterInited))
	pp, ph := procmeshv1connect.NewProcessServiceHandler(&ProcessAPI{
		Mgr: opts.Mgr, Auth: opts.Auth, Degraded: degraded,
		LocalOnly: opts.LocalOnly, LocalID: opts.LocalID, Router: opts.Router, Forward: opts.Forward,
		Process: opts.Process,
	}, intercept)
	mountConnect(engine, pp, ph)
	cp, ch := procmeshv1connect.NewConfigServiceHandler(&ConfigAPI{
		Mgr: opts.Mgr, Auth: opts.Auth, Revs: opts.Store, Degraded: degraded,
		LocalOnly: opts.LocalOnly, LocalID: opts.LocalID, Router: opts.Router, Forward: opts.Forward,
		Process: opts.Process,
	}, intercept)
	mountConnect(engine, cp, ch)
	lp, lh := procmeshv1connect.NewLogServiceHandler(&LogAPI{
		Mgr: opts.Mgr, Auth: opts.Auth,
		LocalOnly: opts.LocalOnly, LocalID: opts.LocalID, Router: opts.Router, Forward: opts.Forward,
	}, intercept)
	mountConnect(engine, lp, lh)
	np, nh := procmeshv1connect.NewNodeServiceHandler(&NodeAPI{
		Deps: opts.Cluster, Auth: opts.Auth, Degraded: degraded,
		LocalOnly: opts.LocalOnly, LocalID: opts.LocalID,
		Store: batchAuditStore(opts),
		IsLeader: func() bool {
			n := opts.Cluster.controlNode()
			return n == nil || n.IsLeader()
		},
		LeaderRoute: opts.LoginLeaderRoute, Forward: nodeForward, Capability: capabilityForward,
	}, intercept)
	mountConnect(engine, np, nh)
	clp, clh := procmeshv1connect.NewClusterServiceHandler(&ClusterAPI{
		Deps: opts.Cluster, Auth: opts.Auth, Degraded: degraded,
		Logger: opts.Logger.With("component", "cluster"),
	}, intercept)
	mountConnect(engine, clp, clh)
	ap, ah := procmeshv1connect.NewAuthServiceHandler(&AuthAPI{
		Auth: opts.Auth, Logger: opts.Logger.With("component", "login"), LocalID: opts.LocalID,
		IsLeader: func() bool {
			n := opts.Cluster.controlNode()
			return n == nil || n.IsLeader()
		},
		HasQuorum: func() bool {
			n := opts.Cluster.controlNode()
			return n == nil || n.HasQuorum()
		},
		LeaderRoute: opts.LoginLeaderRoute, LoginForward: loginForward,
	}, intercept)
	mountConnect(engine, ap, ah)
	up, uh := procmeshv1connect.NewUserServiceHandler(&UserAPI{
		Auth: opts.Auth, LocalOnly: opts.LocalOnly, LocalID: opts.LocalID,
		IsLeader: func() bool {
			n := opts.Cluster.controlNode()
			return n == nil || n.IsLeader()
		},
		LeaderRoute: opts.LoginLeaderRoute, Forward: userForward,
	}, intercept)
	mountConnect(engine, up, uh)
	rp, rh := procmeshv1connect.NewRoleServiceHandler(&RoleAPI{Auth: opts.Auth}, intercept)
	mountConnect(engine, rp, rh)
	gp, gh := procmeshv1connect.NewGroupServiceHandler(&GroupAPI{Auth: opts.Auth}, intercept)
	mountConnect(engine, gp, gh)
	adp, adh := procmeshv1connect.NewAuditServiceHandler(newAuditAPI(opts), intercept)
	mountConnect(engine, adp, adh)
	alp, alh := procmeshv1connect.NewAlertServiceHandler(newAlertAPI(opts), intercept)
	mountConnect(engine, alp, alh)
	bpkup, bkh := procmeshv1connect.NewBackupServiceHandler(newBackupAPI(opts), intercept)
	mountConnect(engine, bpkup, bkh)
	cbp, cbh := procmeshv1connect.NewClusterBackupServiceHandler(&ClusterBackupAPI{
		Auth: opts.Auth, Store: batchAuditStore(opts), ControlFn: opts.Cluster.ControlFn, Router: opts.Router,
		Forward: opts.Forward, LocalOnly: opts.LocalOnly, LocalID: opts.LocalID,
		IsLeader: func() bool { n := opts.Cluster.controlNode(); return n == nil || n.IsLeader() },
		LeaderAddr: func() string {
			n := opts.Cluster.controlNode()
			if n == nil {
				return ""
			}
			return n.LeaderAddr()
		},
		LeaderTerm: func() uint64 {
			n := opts.Cluster.controlNode()
			if n == nil {
				return 0
			}
			return n.CurrentTerm()
		},
		ApplyFn: func(cmd control.Command, timeout time.Duration) error {
			n := opts.Cluster.controlNode()
			if n == nil {
				return errcode.E(errcode.UNAVAILABLE, "control plane unavailable")
			}
			return n.Apply(cmd, timeout)
		},
		DestinationHealth: func(ctx context.Context, sink, profile string) backup.DestinationHealth {
			if opts.Backup == nil {
				return backup.DestinationHealth{Sink: sink, DestinationProfile: profile, Status: "UNKNOWN", ErrorSummary: "backup engine unavailable"}
			}
			return opts.Backup.CheckDestination(ctx, sink, profile)
		},
		DispatchRun: opts.BackupDispatch,
	}, intercept)
	mountConnect(engine, cbp, cbh)
	drp, drh := procmeshv1connect.NewDisasterReplicationServiceHandler(newDisasterReplicationAPI(opts), intercept)
	mountConnect(engine, drp, drh)
	var histStore *store.Store
	if st, ok := opts.Store.(*store.Store); ok {
		histStore = st
	}
	mp, mh := procmeshv1connect.NewMetricsServiceHandler(&MetricsAPI{
		Mgr: opts.Mgr, Auth: opts.Auth, Started: opts.Started, Cluster: opts.Cluster,
		LocalOnly: opts.LocalOnly, LocalID: opts.LocalID, Router: opts.Router, Forward: opts.Forward,
		Degraded: degraded, Metrics: opts.Metrics, Store: histStore,
	}, intercept)
	mountConnect(engine, mp, mh)
	if opts.Batch != nil {
		members := opts.Members
		if members == nil && opts.Router != nil {
			members = opts.Router.Members
		}
		bapi := &BatchAPI{
			Auth: opts.Auth, Engine: opts.Batch, Store: batchAuditStore(opts),
			LocalID: opts.LocalID, Mgr: opts.Mgr, Router: opts.Router, Forward: opts.Forward,
			Members: members, Degraded: s.isDegraded, Process: opts.Process,
		}
		if opts.Batch.Exec == nil {
			opts.Batch.Exec = &batchExecutor{api: bapi}
		}
		if opts.Batch.BindTargets == nil {
			opts.Batch.BindTargets = bapi.bindTargets
		}
		bp, bh := procmeshv1connect.NewBatchServiceHandler(bapi, intercept)
		mountConnect(engine, bp, bh)
	}
	var updateApply LocalApplier
	if a, ok := opts.UpdateLocal.(LocalApplier); ok {
		updateApply = a
	}
	updateAPI := &UpdateAPI{
		Auth: opts.Auth, Checker: opts.Update, Local: opts.UpdateLocal, Applier: updateApply,
		Engine: opts.UpdateEngine, Store: batchAuditStore(opts),
		Cluster: opts.Cluster, LocalID: opts.LocalID, LocalOnly: opts.LocalOnly,
		Router: opts.Router, Forward: opts.Forward, Degraded: s.isDegraded,
	}
	if opts.UpdateEngine != nil {
		if opts.UpdateEngine.SourceAgent == "" {
			opts.UpdateEngine.SourceAgent = opts.LocalID
		}
		if opts.UpdateEngine.Members == nil {
			opts.UpdateEngine.Members = clusterMembership{opts.Cluster}
		}
		if opts.UpdateEngine.Apply == nil {
			opts.UpdateEngine.Apply = updateAPI
		}
		if opts.UpdateEngine.BindTargets == nil {
			opts.UpdateEngine.BindTargets = updateAPI.bindTargets
		}
	}
	updp, updh := procmeshv1connect.NewUpdateServiceHandler(updateAPI, intercept)
	mountConnect(engine, updp, updh)

	legacy, err := localhttp.NewServerOpts(opts.Mgr, opts.Logs, opts.Addr, opts.Degraded, opts.Ready)
	if err != nil {
		return nil, err
	}
	engine.Any("/v1/*path", gin.WrapH(wrapLegacyV1(legacy.Handler, s.clusterInited, s.blockLegacyMutations)))

	engine.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.Status(http.StatusNotFound)
			return
		}
		web.Handler().ServeHTTP(c.Writer, c.Request)
	})

	return s, nil
}

func accessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		started := time.Now()
		c.Next()
		logger.Debug("http request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"duration_ms", time.Since(started).Milliseconds(),
			"remote_addr", c.Request.RemoteAddr,
		)
	}
}

const (
	legacyMutationMsg = "use connect rpc for remote mutations"
	legacyDeniedMsg   = "use connect rpc"
)

func wrapLegacyV1(next http.Handler, inited, blockMutations func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inited != nil && inited() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(localhttp.APIError{
				Code:    string(errcode.DENIED),
				Message: legacyDeniedMsg,
			})
			return
		}
		if blockMutations != nil && blockMutations() && isLegacyProcessMutation(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(localhttp.APIError{
				Code:    string(errcode.UNAVAILABLE),
				Message: legacyMutationMsg,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLegacyProcessMutation(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return strings.HasPrefix(r.URL.Path, "/v1/processes") || strings.HasPrefix(r.URL.Path, "/v1/instances")
	default:
		return false
	}
}

func (s *Server) blockLegacyMutations() bool {
	if s.clusterInited() {
		return true
	}
	// NewServer tests wire Router without Cluster deps. Agent serveHTTP
	// always sets Router, so Router alone is not enough there.
	return s.opts.Router != nil && s.opts.Cluster.Store == nil && s.opts.Cluster.Dir == ""
}

func (s *Server) clusterInited() bool {
	if id := s.opts.Cluster.clusterID(context.Background()); id != "" {
		return true
	}
	if s.opts.Cluster.Dir != "" {
		if _, err := control.LoadAgentCreds(s.opts.Cluster.Dir); err == nil {
			return true
		}
	}
	return false
}

func (s *Server) Serve(l net.Listener) error {
	return s.HTTP.Serve(l)
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.HTTP.Shutdown(ctx)
}

func (s *Server) healthz(c *gin.Context) {
	c.String(http.StatusOK, "ok")
}

func (s *Server) readyz(c *gin.Context) {
	if s.isDegraded() || s.opts.AdmissionReady != nil && s.opts.AdmissionReady() != nil {
		c.String(http.StatusServiceUnavailable, "DEGRADED")
		return
	}
	c.String(http.StatusOK, "ok")
}

func (s *Server) metrics(c *gin.Context) {
	members, alive := clusterMemberCounts(s.opts.Cluster)
	var rpcForward uint64
	if s.rpcForwardTotal != nil {
		rpcForward = s.rpcForwardTotal.Load()
	}
	c.Data(http.StatusOK, prometheusContentType, renderMetrics(
		time.Since(s.opts.Started).Seconds(),
		runningInstances(s.opts.Mgr),
		members,
		alive,
		rpcForward,
		s.controlQuorum(),
		collectBatchMetrics(s.opts.Batch),
		countMetricSampleRows(s.opts.Store),
		backupLastSuccessUnix(s.opts.Backup),
		collectClusterBackupMetrics(s.opts.Cluster),
		s.membershipReconcileStats(),
		collectWorkloadSyncStats(s.opts.Cluster),
	))
}

func (s *Server) membershipReconcileStats() control.MembershipReconcileStats {
	if n := s.opts.Cluster.controlNode(); n != nil {
		return n.MembershipReconcileStats()
	}
	return control.MembershipReconcileStats{}
}

func (s *Server) controlQuorum() int {
	if s.opts.HasQuorum != nil {
		if s.opts.HasQuorum() {
			return 1
		}
		return 0
	}
	if n := s.opts.Cluster.controlNode(); n != nil && n.HasQuorum() {
		return 1
	}
	if s.opts.Auth != nil {
		if st := s.opts.Auth.Store(); st != nil && st.HasQuorum() {
			return 1
		}
	}
	return 0
}

func clusterMemberCounts(d ClusterDeps) (members, alive int) {
	ms := d.members()
	members = len(ms)
	for _, n := range ms {
		if n.State == cluster.StateAlive {
			alive++
		}
	}
	return members, alive
}

func (s *Server) isDegraded() bool {
	if s.opts.Degraded || s.opts.Mgr == nil {
		return true
	}
	if s.opts.Ready != nil && s.opts.Ready() != nil {
		return true
	}
	return false
}

func mountConnect(engine *gin.Engine, path string, h http.Handler) {
	engine.Any(strings.TrimSuffix(path, "/")+"/*path", gin.WrapH(h))
}

func newBackupAPI(opts Options) *BackupAPI {
	return &BackupAPI{
		Engine:    opts.Backup,
		Auth:      opts.Auth,
		Store:     batchAuditStore(opts),
		LocalOnly: opts.LocalOnly,
		LocalID:   opts.LocalID,
		Router:    opts.Router,
		Forward:   opts.Forward,
	}
}

func newDisasterReplicationAPI(opts Options) *DisasterReplicationAPI {
	members := opts.Members
	if members == nil && opts.Router != nil {
		members = opts.Router.Members
	}
	if members == nil {
		members = opts.Cluster.members
	}
	var peerStore *backup.PeerStore
	if opts.Backup != nil && opts.Backup.PeerStore != nil {
		peerStore = opts.Backup.PeerStore
	} else if opts.Cluster.Dir != "" {
		root := opts.Cluster.Dir
		if filepath.Base(root) == "cluster" {
			root = filepath.Dir(root)
		}
		peerStore = &backup.PeerStore{Root: root}
	}
	return &DisasterReplicationAPI{
		ClusterIDFn: func() string { return opts.Cluster.clusterID(context.Background()) },
		NodeID:      opts.LocalID,
		LocalID:     opts.LocalID,
		Auth:        opts.Auth,
		Store:       batchAuditStore(opts),
		StateFn: func() control.State {
			node := opts.Cluster.controlNode()
			if node == nil {
				return *control.NewState()
			}
			return node.View()
		},
		ApplyFn: func(cmd control.Command, timeout time.Duration) error {
			node := opts.Cluster.controlNode()
			if node == nil {
				return errcode.E(errcode.UNAVAILABLE, "control plane unavailable")
			}
			return node.Apply(cmd, timeout)
		},
		IsLeader: func() bool {
			node := opts.Cluster.controlNode()
			return node == nil || node.IsLeader()
		},
		LeaderTerm: func() uint64 {
			node := opts.Cluster.controlNode()
			if node == nil {
				return 0
			}
			return node.CurrentTerm()
		},
		LeaderAddr: func() string {
			node := opts.Cluster.controlNode()
			if node == nil {
				return ""
			}
			return node.LeaderAddr()
		},
		Forward:        opts.Forward,
		Router:         opts.Router,
		LocalOnly:      opts.LocalOnly,
		Backup:         opts.Backup,
		PeerStore:      peerStore,
		Members:        members,
		DispatchRun:    opts.ReplicationDispatch,
		SnapshotLister: opts.Backup,
	}
}

func newAlertAPI(opts Options) *AlertAPI {
	var st *store.Store
	if s, ok := opts.Store.(*store.Store); ok {
		st = s
	}
	members := opts.Members
	if members == nil && opts.Router != nil {
		members = opts.Router.Members
	}
	if members == nil {
		members = opts.Cluster.members
	}
	return &AlertAPI{
		Store:     st,
		Auth:      opts.Auth,
		LocalOnly: opts.LocalOnly,
		LocalID:   opts.LocalID,
		Router:    opts.Router,
		Forward:   opts.Forward,
		Members:   members,
		IsLeader: func() bool {
			n := opts.Cluster.controlNode()
			return n == nil || n.IsLeader()
		},
		LeaderRoute: opts.LoginLeaderRoute,
	}
}

func newAuditAPI(opts Options) *AuditAPI {
	var st *store.Store
	if s, ok := opts.Store.(*store.Store); ok {
		st = s
	}
	members := opts.Members
	if members == nil && opts.Router != nil {
		members = opts.Router.Members
	}
	if members == nil {
		members = opts.Cluster.members
	}
	return &AuditAPI{
		Store:     st,
		Auth:      opts.Auth,
		LocalOnly: opts.LocalOnly,
		LocalID:   opts.LocalID,
		Router:    opts.Router,
		Forward:   opts.Forward,
		Members:   members,
	}
}
