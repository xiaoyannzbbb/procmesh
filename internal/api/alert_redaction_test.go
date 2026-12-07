package api

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/xiaoyannzbbb/procmesh/internal/auth"
	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
	procmeshv1 "github.com/xiaoyannzbbb/procmesh/proto/procmesh/v1"
)

const legacyDeliveryError = `Post "https://fake-user:fake-password@hooks.example/services/fake-service/fake-hook?access_token=fake-token&sign=fake-sign#fake-fragment": context deadline exceeded`

func assertHistoricalErrorRedacted(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{"fake-user", "fake-password", "fake-service", "fake-hook", "fake-token", "fake-sign", "fake-fragment"} {
		if strings.Contains(text, secret) {
			t.Fatalf("historical error leaked fake credential %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "hooks.example") || !strings.Contains(text, "deadline exceeded") {
		t.Fatalf("historical error lost safe diagnostics: %s", text)
	}
}

func TestAlertAPI_HistoricalLastErrorRedactedInListAndGet(t *testing.T) {
	ctx := context.Background()
	st := openStoreAt(t, t.TempDir()+"/legacy-error.db")
	now := time.Now()
	if err := st.UpsertAlert(ctx, store.AlertRecord{AlertID: "old-error", Fingerprint: "PROCESS_EXIT:p1", Type: "PROCESS_EXIT", Severity: "WARNING", State: "FIRING", FirstAt: now, LastAt: now, LastError: legacyDeliveryError}); err != nil {
		t.Fatal(err)
	}
	api := &AlertAPI{Store: st, LocalID: "node-a"}
	listed, err := api.ListAlerts(ctx, connect.NewRequest(&procmeshv1.ListAlertsRequest{}))
	if err != nil || len(listed.Msg.GetEntries()) != 1 {
		t.Fatalf("list: %v", err)
	}
	assertHistoricalErrorRedacted(t, listed.Msg.GetEntries()[0].GetAlert().GetLastError())
	got, err := api.GetAlert(ctx, connect.NewRequest(&procmeshv1.GetAlertRequest{AlertId: "old-error"}))
	if err != nil {
		t.Fatal(err)
	}
	assertHistoricalErrorRedacted(t, got.Msg.GetEntry().GetAlert().GetLastError())
	stored, err := st.GetAlert(ctx, "old-error")
	if err != nil || stored.LastError != legacyDeliveryError {
		t.Fatalf("read boundary unexpectedly modified stored record: %v", err)
	}
}

type legacyAlertClient struct{ recordingAlertClient }

func (c *legacyAlertClient) ListAlerts(context.Context, *connect.Request[procmeshv1.ListAlertsRequest]) (*connect.Response[procmeshv1.ListAlertsResponse], error) {
	return connect.NewResponse(&procmeshv1.ListAlertsResponse{Entries: []*procmeshv1.AlertEntry{{SourceNode: "node-b", Alert: &procmeshv1.Alert{LastError: legacyDeliveryError}}}}), nil
}

func TestAlertAPI_HistoricalRemoteLastErrorRedacted(t *testing.T) {
	api := &AlertAPI{LocalID: "node-a", Forward: &fakeForwarder{alert: &legacyAlertClient{}}, Members: func() []cluster.NodeSummary {
		return []cluster.NodeSummary{{NodeID: "node-b", State: cluster.StateAlive, RPCAddress: "127.0.0.1:9003"}}
	}}
	resp, err := api.ListAlerts(context.Background(), connect.NewRequest(&procmeshv1.ListAlertsRequest{}))
	if err != nil || len(resp.Msg.GetEntries()) != 1 {
		t.Fatalf("remote list: %v", err)
	}
	assertHistoricalErrorRedacted(t, resp.Msg.GetEntries()[0].GetAlert().GetLastError())
}

func TestAlertAPI_TestChannelSanitizesCustomSenderErrorAndDetails(t *testing.T) {
	e := newRBACEnv(t)
	applyAuthCmd(t, e.svc, control.CmdAlertChannelPut, control.AlertChannelPutBody{ChannelID: "ding-redact", Type: "DINGTALK", Name: "ops", Enabled: true, ConfigJSON: `{"webhook_url":"https://hooks.example/fake-hook?access_token=fake-token","secret":"fake-config-secret"}`})
	sendErr := &url.Error{Op: "Post", URL: "https://fake-user:fake-password@hooks.example/fake-hook?access_token=fake-token&sign=fake-sign#fake-fragment", Err: errors.New("deadline exceeded; provider echoed fake-config-secret")}
	api := &AlertAPI{Auth: e.svc, Sender: &captureAlertSender{err: sendErr}}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-admin", Username: "admin"})
	_, err := api.TestAlertChannel(ctx, connect.NewRequest(&procmeshv1.TestAlertChannelRequest{Meta: &procmeshv1.MutationMeta{OperationId: "op-redact", Operator: "admin"}, ChannelId: "ding-redact"}))
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("want connect error, got %v", err)
	}
	assertHistoricalErrorRedacted(t, err.Error())
	if strings.Contains(err.Error(), "fake-config-secret") {
		t.Fatalf("configured secret leaked: %v", err)
	}
	for _, d := range ce.Details() {
		v, detailErr := d.Value()
		if detailErr != nil {
			t.Fatal(detailErr)
		}
		if info, ok := v.(*procmeshv1.ErrorInfo); ok {
			assertHistoricalErrorRedacted(t, info.GetMessage())
			if strings.Contains(info.GetMessage(), "fake-config-secret") {
				t.Fatalf("configured secret leaked in detail: %s", info.GetMessage())
			}
		}
	}
}

func TestAlertAPI_TestChannelSanitizesExistingConnectError(t *testing.T) {
	e := newRBACEnv(t)
	applyAuthCmd(t, e.svc, control.CmdAlertChannelPut, control.AlertChannelPutBody{ChannelID: "hook-redact", Name: "ops", Type: "WEBHOOK", Enabled: true, ConfigJSON: `{"url":"https://hooks.example/fake-hook","hmac_secret":"fake-config-secret"}`})
	sendErr := connect.NewError(connect.CodeUnavailable, errors.New(legacyDeliveryError+"; fake-config-secret"))
	api := &AlertAPI{Auth: e.svc, Sender: &captureAlertSender{err: sendErr}}
	ctx := WithPrincipal(context.Background(), auth.Principal{UserID: "user-admin", Username: "admin"})
	_, err := api.TestAlertChannel(ctx, connect.NewRequest(&procmeshv1.TestAlertChannelRequest{Meta: &procmeshv1.MutationMeta{OperationId: "op-redact-connect", Operator: "admin"}, ChannelId: "hook-redact"}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("delivery error classification changed: %v", err)
	}
	assertHistoricalErrorRedacted(t, err.Error())
	if strings.Contains(err.Error(), "fake-config-secret") {
		t.Fatalf("unwrapped connect error leaked configured secret: %v", err)
	}
}
