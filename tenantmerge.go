package events

import (
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// Tenant merge: auth merges a business (the source) into another (the target) as one more of its
// outlets. auth sends auth.tenant.merge.requested on its "auth" stream; each service named in the
// request's steps moves what the source holds there and answers on
// <service>.tenant.merge.completed or <service>.tenant.merge.failed (aggregate
// <service>.tenant.merge, aggregate id the merge id, tenant the target). Design: auth-api
// docs/superpowers/specs/2026-12-19-tenant-merge-design.md.

const (
	AuthStream                  = "auth"
	TenantMergeRequestedSubject = "auth.tenant.merge.requested"
	TenantMergeCompleted        = "completed"
	TenantMergeFailed           = "failed"
)

// TenantMergeStep is one service's entry in a request. History asks the service to move the
// source's past activity too (the owner ticks it per service in the dry run).
type TenantMergeStep struct {
	Service string `json:"service"`
	History bool   `json:"history"`
}

// TenantMergeOutlet is one outlet of the source as it is now in the target. Its id did not change.
type TenantMergeOutlet struct {
	ID   uuid.UUID `json:"id"`
	Code string    `json:"code"`
	Name string    `json:"name"`
}

// TenantMergeRequest is the payload of auth.tenant.merge.requested.
type TenantMergeRequest struct {
	MergeID    uuid.UUID `json:"merge_id"`
	SourceID   uuid.UUID `json:"source_tenant_id"`
	SourceSlug string    `json:"source_slug"`
	TargetID   uuid.UUID `json:"target_tenant_id"`
	TargetSlug string    `json:"target_slug"`
	// HQOutletID is the outlet the source as a whole became; rows of the source that name no
	// outlet are tagged with it. Empty when the source had no outlet to move.
	HQOutletID uuid.UUID           `json:"hq_outlet_id"`
	Outlets    []TenantMergeOutlet `json:"outlets"`
	OutletMap  map[string]string   `json:"outlet_map"`
	Steps      []TenantMergeStep   `json:"steps"`
}

// ParseTenantMergeRequest reads a merge request from its shared-events envelope.
func ParseTenantMergeRequest(data []byte) (TenantMergeRequest, error) {
	var env struct {
		Payload TenantMergeRequest `json:"payload"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return TenantMergeRequest{}, err
	}
	r := env.Payload
	switch {
	case r.MergeID == uuid.Nil:
		return r, errors.New("merge request without merge_id")
	case r.SourceID == uuid.Nil || r.TargetID == uuid.Nil:
		return r, errors.New("merge request without both tenants")
	case r.SourceID == r.TargetID:
		return r, errors.New("merge request into the same tenant")
	}
	return r, nil
}

// StepFor is the request's entry for service, false when the request does not ask for it (a
// retry names only the step being retried).
func (r TenantMergeRequest) StepFor(service string) (TenantMergeStep, bool) {
	for _, st := range r.Steps {
		if st.Service == service {
			return st, true
		}
	}
	return TenantMergeStep{}, false
}

// TenantMergeAnswer is service's answer to r. outcome is TenantMergeCompleted or
// TenantMergeFailed; extra adds keys such as rows, moved and reason, which auth reads.
func TenantMergeAnswer(service string, r TenantMergeRequest, outcome string, extra map[string]any) *Event {
	payload := map[string]any{"merge_id": r.MergeID.String(), "service": service}
	for k, v := range extra {
		payload[k] = v
	}
	ev := NewEvent(outcome, service+".tenant.merge", r.MergeID, r.TargetID, payload)
	ev.TenantSlug = r.TargetSlug
	return ev
}
