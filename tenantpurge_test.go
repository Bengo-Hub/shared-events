package events

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

func TestBeforePurgeRunsOnlyForAConfirmedPurge(t *testing.T) {
	tenant := uuid.New()
	var got []uuid.UUID
	p := &TenantPurger{Service: "test", BeforePurge: func(_ context.Context, id uuid.UUID) { got = append(got, id) }}

	for _, c := range []struct {
		name   string
		reason string
		want   int
	}{{"unknown reason", "something_else", 0}, {"confirmed", PurgeReasonTenantDeleted, 1}} {
		data, err := NewTenantPurgeEvent(tenant, "acme", c.reason).ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		p.handle(&nats.Msg{Data: data}) // no database: the row delete fails after the hook
		if len(got) != c.want {
			t.Fatalf("%s: hook ran %d times, want %d", c.name, len(got), c.want)
		}
	}
	if got[0] != tenant {
		t.Fatalf("hook got tenant %s, want %s", got[0], tenant)
	}
}
