package relaytest

import (
	"context"
	"errors"
	"sync"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
)

type Identity struct{ MultiUser, StepUp bool }

func (i Identity) Enabled() bool        { return true }
func (i Identity) MountAuth(ext.Router) {}
func (i Identity) Caps() ext.IdentityCaps {
	return ext.IdentityCaps{MultiUser: i.MultiUser, StepUp: i.StepUp}
}
func (i Identity) VerifyIdentity(_ context.Context, bearer string) (ext.Principal, error) {
	if bearer == "" {
		return ext.Principal{}, errors.New("unauthorized")
	}
	return ext.Principal{Actor: bearer, Kind: ext.CredentialWeb}, nil
}

// The provider fixture stores resource state only; lifecycle and billing remain
// the production service and SQL stores.
type ContainerProvider struct {
	mu               sync.Mutex
	creates, deletes int
	Fail             error
	FailOnce         error
	failedRef        containerprovider.Reference
	Egress           string
	OnDelete         func() // runs while a deletion is in progress
}

func (p *ContainerProvider) Create(_ context.Context, r containerprovider.Request) (containerprovider.Reference, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates++
	if p.Fail != nil {
		return containerprovider.Reference{}, p.Fail
	}
	return containerprovider.Reference{GroupID: "eci-" + r.ID, Egress: "nat"}, nil
}
func (p *ContainerProvider) EgressIP(ip string) bool { return ip != "" && ip == p.Egress }

func (p *ContainerProvider) Delete(_ context.Context, ref containerprovider.Reference) error {
	if p.OnDelete != nil {
		p.OnDelete()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deletes++
	if p.FailOnce != nil {
		err := p.FailOnce
		p.failedRef, p.FailOnce = ref, nil
		return err
	}
	return p.Fail
}
func (p *ContainerProvider) Status(_ context.Context, ref containerprovider.Reference) (containerprovider.Status, error) {
	return containerprovider.Status{State: "Running", Reference: ref, Detail: &containerprovider.Detail{Events: []containerprovider.Event{{Type: "Warning", Reason: "Failed", Message: "fixture pull failed"}}}}, nil
}

func (p *ContainerProvider) Creates() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.creates
}
func (p *ContainerProvider) Deletes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deletes
}
func (p *ContainerProvider) FailedRef() containerprovider.Reference {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failedRef
}
