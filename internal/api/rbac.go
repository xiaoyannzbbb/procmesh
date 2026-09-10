package api

import (
	"context"
	"strings"

	"github.com/xiaoyannzbbb/procmesh/internal/auth"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
)

// requirePerm 在 svc==nil 或无 Principal 时放行（旧单测 / 未入群）。
// local 区分本机 process 读写与远程 Mutation：失 quorum 时本机只做 Allow，远程查 cache TTL。
func requirePerm(ctx context.Context, svc *auth.Service, perm, targetNode string, write, local bool) error {
	if svc == nil {
		return nil
	}
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return nil
	}
	var err error
	if write {
		err = svc.AllowWrite(p, perm, targetNode, local)
	} else {
		err = svc.Allow(p, perm, targetNode)
	}
	if err != nil {
		return ToConnect(err)
	}
	return nil
}

func requireAnyPerm(ctx context.Context, svc *auth.Service, perm string) error {
	if svc == nil {
		return nil
	}
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return nil
	}
	if err := svc.AllowAny(p, perm); err != nil {
		return ToConnect(err)
	}
	return nil
}

func requirePermOn(ctx context.Context, svc *auth.Service, perm string, t control.CheckTarget, write, local bool) error {
	if svc == nil {
		return nil
	}
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return nil
	}
	if write {
		if err := svc.AllowWriteOn(p, perm, t, local); err != nil {
			return ToConnect(err)
		}
		return nil
	}
	if err := svc.AllowOn(p, perm, t); err != nil {
		return ToConnect(err)
	}
	return nil
}

func hopTarget(local bool, rt Route, localID string) string {
	if !local {
		return rt.NodeID
	}
	return localID
}

func requireRoutePerm(ctx context.Context, svc *auth.Service, perm string, local bool, rt Route, localID string, write bool) error {
	return requirePerm(ctx, svc, perm, hopTarget(local, rt, localID), write, local)
}

func requireHopPerm(ctx context.Context, svc *auth.Service, procedure, localID string) error {
	perm, write, ok := hopRPCPerm(procedure)
	if !ok {
		return nil
	}
	// These RPCs need the Owner's process spec group for CheckTarget; the hop
	// interceptor only proves the principal owns the permission in some scope.
	name := rpcName(procedure)
	if strings.HasPrefix(perm, "process.") || (strings.Contains(procedure, "DisasterReplicationService") && (name == "PrepareRecoverableSnapshotRestore" || name == "RestoreRecoverableSnapshot")) {
		return requireAnyPerm(ctx, svc, perm)
	}
	return requirePerm(ctx, svc, perm, localID, write, true)
}

func hopRPCPerm(procedure string) (perm string, write bool, ok bool) {
	name := rpcName(procedure)
	switch {
	case strings.Contains(procedure, "ClusterBackupService"):
		return clusterBackupHopPerm(name)
	case strings.Contains(procedure, "DisasterReplicationService"):
		return replicationHopPerm(name)
	}
	switch name {
	case "ListProcesses", "GetProcess":
		return auth.PermProcessRead, false, true
	case "DeleteProcess":
		return auth.PermProcessDelete, true, true
	case "StartProcess":
		return auth.PermProcessStart, true, true
	case "StopProcess", "KillProcess":
		return auth.PermProcessStop, true, true
	case "RestartProcess":
		return auth.PermProcessRestart, true, true
	case "ResetFailure", "AdoptInstance":
		return auth.PermProcessUpdate, true, true
	case "GetConfig", "History", "Diff":
		return auth.PermProcessConfigRead, false, true
	case "UpdateConfig", "Rollback":
		return auth.PermProcessConfigUpdate, true, true
	case "TailLogs", "StreamLogs":
		return auth.PermProcessLogsRead, false, true
	case "DownloadLogs":
		return auth.PermProcessLogsDownload, false, true
	case "ListAudit":
		return auth.PermAuditRead, false, true
	case "ListAlerts", "GetAlert", "ListAlertChannels", "GetAlertPolicy":
		return auth.PermAlertRead, false, true
	case "PutAlertChannel", "DeleteAlertChannel", "TestAlertChannel", "PutAlertPolicy":
		return auth.PermAlertManage, true, true
	case "GetAgentMetrics", "GetNodeHistory":
		return auth.PermClusterRead, false, true
	case "GetProcessMetrics", "GetProcessHistory":
		return auth.PermProcessRead, false, true
	case "ListBackups", "GetBackup":
		return auth.PermBackupRead, false, true
	case "CreateBackup", "DeleteBackup", "RestoreBackup", "PutPeerSnapshot":
		return auth.PermBackupManage, true, true
	case "GetTopology", "ListPolicies", "GetPolicy", "ListRuns", "GetRun", "ListRecoverableSnapshots":
		return auth.PermReplicationRead, false, true
	case "PrepareRecoverableSnapshotRestore":
		return auth.PermBackupManage, false, true
	case "RestoreRecoverableSnapshot":
		return auth.PermBackupManage, true, true
	case "GeneratePolicyDraft":
		return auth.PermReplicationManage, false, true
	case "ApplyPolicyDraft", "UpdatePolicy", "DeletePolicy", "StartRun", "RetryFailedRoutes", "VerifyReplica":
		return auth.PermReplicationManage, true, true
	case "GetLocalUpdateInfo":
		return auth.PermClusterRead, false, true
	case "ApplyNode":
		return auth.PermNodeManage, true, true
	case "CreateJoinToken":
		return auth.PermNodeManage, true, true
	case "CheckMembership":
		return auth.PermClusterRead, false, true
	case "ReconcileMembership":
		return auth.PermClusterManage, true, true
	default:
		// ApplyProcess 的 create/update 由 handler 判定
		return "", false, false
	}
}

func rpcName(procedure string) string {
	if i := strings.LastIndex(procedure, "/"); i >= 0 {
		return procedure[i+1:]
	}
	return procedure
}

func clusterBackupHopPerm(name string) (string, bool, bool) {
	switch name {
	case "ListPolicies", "ValidatePolicy", "GetRun", "ListRuns", "GetDestinationHealth":
		return auth.PermBackupRead, false, true
	case "CreatePolicy", "UpdatePolicy", "DeletePolicy", "StartRun", "RetryFailedTasks":
		return auth.PermBackupManage, true, true
	default:
		return "", false, false
	}
}

func replicationHopPerm(name string) (string, bool, bool) {
	switch name {
	case "GetTopology", "ListPolicies", "GetPolicy", "ListRuns", "GetRun", "ListRecoverableSnapshots":
		return auth.PermReplicationRead, false, true
	case "GeneratePolicyDraft":
		return auth.PermReplicationManage, false, true
	case "PrepareRecoverableSnapshotRestore":
		return auth.PermBackupManage, false, true
	case "RestoreRecoverableSnapshot":
		return auth.PermBackupManage, true, true
	case "ApplyPolicyDraft", "UpdatePolicy", "DeletePolicy", "StartRun", "RetryFailedRoutes", "VerifyReplica":
		return auth.PermReplicationManage, true, true
	default:
		return "", false, false
	}
}
