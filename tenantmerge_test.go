package events

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestParseTenantMergeRequest(t *testing.T) {
	id, src, tgt, hq := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	raw, _ := json.Marshal(map[string]any{"payload": map[string]any{
		"merge_id": id, "source_tenant_id": src, "source_slug": "the-nook", "target_tenant_id": tgt,
		"target_slug": "urban-loft", "hq_outlet_id": hq,
		"outlets":    []map[string]any{{"id": hq, "code": "NOOK", "name": "The Nook"}},
		"outlet_map": map[string]string{hq.String(): "NOOK"},
		"steps":      []map[string]any{{"service": "notifications"}, {"service": "marketflow", "history": true}},
	}})
	r, err := ParseTenantMergeRequest(raw)
	if err != nil || r.MergeID != id || r.HQOutletID != hq || len(r.Outlets) != 1 || r.Outlets[0].Code != "NOOK" {
		t.Fatalf("%+v %v", r, err)
	}
	if st, ok := r.StepFor("marketflow"); !ok || !st.History {
		t.Fatalf("marketflow step %+v %v", st, ok)
	}
	if _, ok := r.StepFor("treasury"); ok {
		t.Fatal("treasury is not asked")
	}
	for name, payload := range map[string]map[string]any{
		"no merge id": {"source_tenant_id": src, "target_tenant_id": tgt},
		"one tenant":  {"merge_id": id, "source_tenant_id": src},
		"same tenant": {"merge_id": id, "source_tenant_id": src, "target_tenant_id": src},
	} {
		raw, _ := json.Marshal(map[string]any{"payload": payload})
		if _, err := ParseTenantMergeRequest(raw); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestTenantMergeAnswer(t *testing.T) {
	r := TenantMergeRequest{MergeID: uuid.New(), TargetID: uuid.New()}
	ev := TenantMergeAnswer("marketflow", r, TenantMergeFailed, map[string]any{"reason": "no outlet"})
	if ev.Subject() != "marketflow.tenant.merge.failed" || ev.AggregateID != r.MergeID || ev.TenantID != r.TargetID {
		t.Fatalf("%s %s %s", ev.Subject(), ev.AggregateID, ev.TenantID)
	}
	if ev.Payload["service"] != "marketflow" || ev.Payload["merge_id"] != r.MergeID.String() || ev.Payload["reason"] != "no outlet" {
		t.Fatalf("payload %v", ev.Payload)
	}
}
