package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/errcode"
)

type deliveryDoerFunc func(*http.Request) (*http.Response, error)

func (f deliveryDoerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func assertDeliverySecretsHidden(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("delivery error contains fake secret %q: %s", secret, text)
		}
	}
}

// Removing sanitization at Send's exit must expose both the configured token
// and the signature generated for the final, exhausted HTTP attempt.
func TestChannelSendRedactsDingTalkTimeoutAfterRetries(t *testing.T) {
	var original *url.Error
	var signature string
	var attempts, sleeps int
	sender := &ChannelSender{
		Attempts: 3,
		Sleep:    func(time.Duration) { sleeps++ },
		HTTP: deliveryDoerFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			signature = req.URL.Query().Get("sign")
			original = &url.Error{Op: "Post", URL: req.URL.String(), Err: context.DeadlineExceeded}
			return nil, original
		}),
	}
	ch := control.AlertChannel{Type: "DINGTALK", Enabled: true, ConfigJSON: `{"webhook_url":"https://fake-user:fake-pass@oapi.example/robot/fake-path?access_token=fake-token#fake-fragment","secret":"fake-ding-secret"}`}
	err := sender.Send(context.Background(), ch, sampleAlert())
	if err == nil || attempts != 3 || sleeps != 2 || signature == "" {
		t.Fatalf("err=%v attempts=%d sleeps=%d signed=%v", err, attempts, sleeps, signature != "")
	}
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), MapDeliveryError(err).Error()} {
		assertDeliverySecretsHidden(t, text, "fake-user", "fake-pass", "fake-path", "fake-token", "fake-fragment", "fake-ding-secret", signature, url.QueryEscape(signature), "access_token=", "sign=")
		if !strings.Contains(text, "oapi.example") || !strings.Contains(text, "deadline exceeded") {
			t.Fatalf("lost safe transport diagnostics: %s", text)
		}
	}
	var gotURL *url.Error
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &gotURL) || gotURL != original {
		t.Fatalf("transport cause was not preserved: %v", err)
	}
	if !errcode.Is(MapDeliveryError(err), errcode.TIMEOUT) {
		t.Fatalf("timeout mapping changed: %v", MapDeliveryError(err))
	}
}

func TestChannelSendRedactsTransportAndConfigErrors(t *testing.T) {
	t.Run("transport echoes configured headers and secret", func(t *testing.T) {
		cause := errors.New("transport rejected fake-header-credential and fake-hmac-secret")
		sender := &ChannelSender{Attempts: 1, HTTP: deliveryDoerFunc(func(*http.Request) (*http.Response, error) { return nil, cause })}
		ch := control.AlertChannel{Type: "WEBHOOK", Enabled: true, ConfigJSON: `{"url":"https://hook.example/fake-hook-path","hmac_secret":"fake-hmac-secret","headers":{"X-Credential":"fake-header-credential"}}`}
		err := sender.Send(context.Background(), ch, sampleAlert())
		if err == nil || !errors.Is(err, cause) {
			t.Fatalf("lost transport cause: %v", err)
		}
		assertDeliverySecretsHidden(t, err.Error(), "fake-header-credential", "fake-hmac-secret")
		if !errcode.Is(MapDeliveryError(err), errcode.UNAVAILABLE) {
			t.Fatalf("transport mapping changed: %v", MapDeliveryError(err))
		}
	})
	t.Run("malformed URL", func(t *testing.T) {
		sender := &ChannelSender{Attempts: 1}
		err := sender.Send(context.Background(), control.AlertChannel{Type: "WEBHOOK", Enabled: true, ConfigJSON: `{"url":"https://fake-user:fake-password@hook.example/fake-path%zz?token=fake-query"}`}, sampleAlert())
		if err == nil || !strings.Contains(err.Error(), "invalid URL escape") {
			t.Fatalf("lost configuration diagnostic: %v", err)
		}
		assertDeliverySecretsHidden(t, err.Error(), "fake-user", "fake-password", "fake-path", "fake-query")
	})
	t.Run("invalid header value", func(t *testing.T) {
		sender := &ChannelSender{Attempts: 1}
		err := sender.Send(context.Background(), control.AlertChannel{Type: "WEBHOOK", Enabled: true, ConfigJSON: `{"url":"https://hook.example/fake-path?token=fake-query","headers":{"X-Credential":"fake-header\ninvalid"}}`}, sampleAlert())
		if err == nil || !strings.Contains(err.Error(), "invalid header") {
			t.Fatalf("lost header diagnostic: %v", err)
		}
		assertDeliverySecretsHidden(t, err.Error(), "fake-path", "fake-query", "fake-header")
	})
}

func TestChannelSendRedactsProviderEchoWithoutChangingBusinessError(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 310000, "errmsg": "signature mismatch for fake-provider-secret, fake-access-token and https://hooks.example/services/fake-service/fake-hook"})
	}))
	t.Cleanup(srv.Close)
	config, _ := json.Marshal(map[string]string{"webhook_url": srv.URL + "?access_token=fake-access-token", "secret": "fake-provider-secret"})
	err := (&ChannelSender{HTTP: srv.Client(), Sleep: func(time.Duration) {}}).Send(context.Background(), control.AlertChannel{Type: "DINGTALK", Enabled: true, ConfigJSON: string(config)}, sampleAlert())
	if err == nil || !errcode.Is(err, errcode.INVALID) || !errcode.Is(MapDeliveryError(err), errcode.INVALID) || calls != 1 {
		t.Fatalf("business error classification/retry changed: err=%v calls=%d", err, calls)
	}
	assertDeliverySecretsHidden(t, err.Error(), "fake-provider-secret", "fake-access-token", "fake-service", "fake-hook")
	if !strings.Contains(err.Error(), "DingTalk error 310000") || !strings.Contains(err.Error(), "signature mismatch") {
		t.Fatalf("lost safe provider diagnostic: %v", err)
	}
}

func TestChannelSendRedactsSMTPPasswordEcho(t *testing.T) {
	cause := errors.New("SMTP 535 rejected fake-smtp-password")
	sender := &ChannelSender{Attempts: 1, DialSMTP: func(string, EmailConfig) (smtpSendCloser, error) { return nil, cause }}
	err := sender.Send(context.Background(), control.AlertChannel{Type: "EMAIL", Enabled: true, ConfigJSON: `{"smtp_host":"mail.example","smtp_port":587,"from":"a@example","to":["b@example"],"password":"fake-smtp-password"}`}, sampleAlert())
	if err == nil || !errors.Is(err, cause) {
		t.Fatalf("SMTP cause was not preserved: %v", err)
	}
	assertDeliverySecretsHidden(t, err.Error(), "fake-smtp-password")
	if !strings.Contains(err.Error(), "SMTP 535 rejected") {
		t.Fatalf("lost SMTP response class: %v", err)
	}
}

func TestChannelSendRedactsGeneratedSignatureEcho(t *testing.T) {
	for _, typ := range []string{"DINGTALK", "WEBHOOK"} {
		t.Run(typ, func(t *testing.T) {
			var signature string
			sender := &ChannelSender{Attempts: 1, HTTP: deliveryDoerFunc(func(req *http.Request) (*http.Response, error) {
				signature = req.URL.Query().Get("sign")
				if typ == "WEBHOOK" {
					signature = req.Header.Get("X-ProcMesh-Signature")
				}
				return nil, errors.New("transport echoed " + signature)
			})}
			config := `{"webhook_url":"https://oapi.example/robot","secret":"fake-secret"}`
			if typ == "WEBHOOK" {
				config = `{"url":"https://hook.example/services/fake-hook","hmac_secret":"fake-hmac-secret"}`
			}
			err := sender.Send(context.Background(), control.AlertChannel{Type: typ, Enabled: true, ConfigJSON: config}, sampleAlert())
			if err == nil || signature == "" {
				t.Fatalf("missing signature/error: signed=%v err=%v", signature != "", err)
			}
			assertDeliverySecretsHidden(t, err.Error(), signature)
		})
	}
}

func TestSanitizeDeliveryErrorTextKeepsDiagnosticsAndRemovesHistoricalCredentials(t *testing.T) {
	cases := []string{
		`Post "https://fake-user:fake-password@hook.example/services/fake-path?token=fake-token&sign=fake-sign#fake-fragment": timeout`,
		`provider rejected {"password":"fake-password","secret":"fake-secret","access_token":"fake-token"}; HTTP 403`,
		`Authorization: Bearer fake-bearer-token; connection refused`,
		`Post "https://hook.example/fake-path with spaces/fake-remainder%zz?token=fake-token": invalid URL escape`,
		`provider rejected https://fake-user:fake'password@hook.example/fake-path?token=fake-token`,
	}
	for _, text := range cases {
		got := SanitizeDeliveryErrorText(text)
		assertDeliverySecretsHidden(t, got, "fake-user", "fake-password", "fake-path", "fake-remainder", "fake-token", "fake-sign", "fake-secret", "fake-fragment", "fake-bearer-token")
		if got == "" {
			t.Fatal("empty safe error")
		}
	}
	if got := SanitizeDeliveryErrorText("SMTP 535 authentication rejected"); got != "SMTP 535 authentication rejected" {
		t.Fatalf("lost credential-free diagnostic: %s", got)
	}
}

func TestSanitizeDeliveryErrorPreservesClassificationAndEncodedSecrets(t *testing.T) {
	if SanitizeDeliveryError(control.AlertChannel{}, nil) != nil || MapDeliveryError(nil) != nil {
		t.Fatal("nil delivery error changed")
	}
	ch := control.AlertChannel{ConfigJSON: `{"password":"fake pass/+","headers":{"Authorization":"Bearer fake-bearer-token"}}`}
	cause := errcode.E(errcode.INVALID, "provider rejected fake pass/+ and fake+pass%2F%2B and fake-bearer-token")
	err := SanitizeDeliveryError(ch, cause)
	var coded *errcode.Error
	if !errors.Is(err, cause) || !errors.As(err, &coded) || coded != cause || !errcode.Is(MapDeliveryError(err), errcode.INVALID) {
		t.Fatalf("classification or cause changed: %v", err)
	}
	assertDeliverySecretsHidden(t, err.Error(), "fake pass/+", "fake+pass%2F%2B", "fake-bearer-token")
}

func TestMapDeliveryErrorSanitizesRawNetworkTimeoutPreservingCause(t *testing.T) {
	cause := &net.DNSError{Err: "i/o timeout", Name: "hook.example", IsTimeout: true}
	raw := &url.Error{Op: "Post", URL: "https://fake-user:fake-password@hook.example/fake-path?token=fake-token", Err: cause}
	err := MapDeliveryError(raw)
	var network net.Error
	var transport *url.Error
	if !errcode.Is(err, errcode.TIMEOUT) || !errors.Is(err, cause) || !errors.As(err, &network) || !network.Timeout() || !errors.As(err, &transport) || transport != raw {
		t.Fatalf("network timeout classification/cause changed: %v", err)
	}
	assertDeliverySecretsHidden(t, err.Error(), "fake-user", "fake-password", "fake-path", "fake-token")
}
