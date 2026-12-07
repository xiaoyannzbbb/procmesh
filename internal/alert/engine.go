package alert

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/errcode"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
)

type Event struct {
	Type        Type
	NodeID      string
	Hostname    string
	ProcessID   string
	ProcessName string
	ClusterID   string
	Payload     map[string]any
	At          time.Time
	Firing      bool
}

type Sender interface {
	Send(ctx context.Context, ch control.AlertChannel, rec store.AlertRecord) error
}

type Engine struct {
	Store           *store.Store
	NodeID          string
	NewID           func() string
	Policy          func() control.AlertPolicy
	Channels        func() []control.AlertChannel
	Sender          Sender
	Audit           func(action, result, meta string) // 可空
	OnSendError     func(ch control.AlertChannel, err error)
	CanSend         func(store.AlertRecord) bool // revalidate cluster sender eligibility
	Now             func() time.Time
	DeliveryTimeout time.Duration
	deliveryMu      sync.Mutex
	wakeOnce        sync.Once
	wake            chan struct{}
}

func (e *Engine) Observe(ctx context.Context, ev Event) (store.AlertRecord, error) {
	if requiresProcessID(ev.Type) && ev.ProcessID == "" {
		return store.AlertRecord{}, errcode.E(errcode.INVALID, "process_id")
	}

	fp := Fingerprint(ev.Type, ev.NodeID, ev.ProcessID, ev.ClusterID)
	rec, err := e.Store.GetAlertByFingerprint(ctx, fp)
	if err != nil {
		if !errcode.Is(err, errcode.NOT_FOUND) {
			return store.AlertRecord{}, err
		}
		id := ""
		if e.NewID != nil {
			id = e.NewID()
		}
		rec = store.AlertRecord{
			AlertID:     id,
			Fingerprint: fp,
			FirstAt:     ev.At,
		}
	}

	rec.Type = string(ev.Type)
	rec.Severity = string(DefaultSeverity(ev.Type))
	rec.NodeID = ev.NodeID
	rec.ProcessID = ev.ProcessID
	rec.PayloadJSON = marshalPayload(payloadWithDisplayNames(ev.Payload, ev.Hostname, ev.ProcessName))

	notify := false
	if ev.Firing {
		rec.State = string(StateFiring)
		rec.LastAt = ev.At
		rec.ResolvedAt = time.Time{}
		notify = true
	} else if rec.State == string(StateResolved) {
		rec.LastAt = ev.At
		notify = e.policy().NotifyOnResolve
	} else {
		rec.State = string(StateResolved)
		rec.LastAt = ev.At
		rec.ResolvedAt = ev.At
		notify = e.policy().NotifyOnResolve
	}

	channelIDs := make([]string, 0)
	for _, ch := range e.channels() {
		if ch.Enabled && ch.Type != "WEB" {
			channelIDs = append(channelIDs, ch.ChannelID)
		}
	}
	if err := e.Store.UpsertAlertAndQueue(ctx, rec, channelIDs, notify, time.Duration(e.policy().DedupWindowSec)*time.Second); err != nil {
		return store.AlertRecord{}, err
	}
	select {
	case e.wakeChan() <- struct{}{}:
	default:
	}
	return e.Store.GetAlertByFingerprint(ctx, fp)
}

func (e *Engine) policy() control.AlertPolicy {
	if e.Policy == nil {
		return control.DefaultAlertPolicy()
	}
	return e.Policy()
}

func (e *Engine) channels() []control.AlertChannel {
	if e.Channels == nil {
		return nil
	}
	return e.Channels()
}

func marshalPayload(p map[string]any) string {
	if len(p) == 0 {
		return "{}"
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func payloadWithDisplayNames(payload map[string]any, hostname, processName string) map[string]any {
	if hostname == "" && processName == "" {
		return payload
	}
	out := make(map[string]any, len(payload)+2)
	for key, value := range payload {
		out[key] = value
	}
	if hostname != "" {
		out["hostname"] = hostname
	}
	if processName != "" {
		out["process_name"] = processName
	}
	return out
}
