package provider

import "sync/atomic"

type ID string

// Configured contains operator configuration, not observations of health or
// available capacity.
type Configured struct {
	ID                                      ID
	Approved, Endorsed, AllowApprovedUpload bool
	HasCreationEndpoint                     bool
}

// Policy evaluates the configured provider set. AddConfigured must be called
// in configuration order and finish before the policy is used concurrently.
// Its zero value represents an empty configuration.
type Policy struct {
	configuredReplicaCount int
	replicaEligible        map[ID]struct{}
	uploadCandidates       []ID
	hasEndorsedUpload      bool
	sequence               atomic.Uint64
}

// AddConfigured records a provider and returns whether it can be considered
// for new replicas. Ineligibility does not invalidate existing work.
func (p *Policy) AddConfigured(c Configured) (replicaEligible bool) {
	replicaEligible = c.Approved || c.Endorsed
	if replicaEligible {
		if p.replicaEligible == nil {
			p.replicaEligible = make(map[ID]struct{})
		}
		p.replicaEligible[c.ID] = struct{}{}
		p.configuredReplicaCount++
	}
	if !c.HasCreationEndpoint {
		return replicaEligible
	}
	if c.Endorsed {
		if !p.hasEndorsedUpload {
			// An endorsed candidate supersedes all approved-only exceptions.
			p.uploadCandidates = p.uploadCandidates[:0]
			p.hasEndorsedUpload = true
		}
		p.uploadCandidates = append(p.uploadCandidates, c.ID)
	} else if !p.hasEndorsedUpload && c.Approved && c.AllowApprovedUpload {
		p.uploadCandidates = append(p.uploadCandidates, c.ID)
	}
	return replicaEligible
}

// ConfiguredReplicaCount is an upper bound, not an observation of usable
// replicas, funding, or provider health.
func (p *Policy) ConfiguredReplicaCount() int { return p.configuredReplicaCount }

// EligibleReplica reports configured eligibility for new replicas, not health
// or capacity. Existing work remains valid when eligibility changes.
func (p *Policy) EligibleReplica(id ID) bool {
	_, ok := p.replicaEligible[id]
	return ok
}

// SelectUpload selects the next candidate from the highest eligible tier.
func (p *Policy) SelectUpload() (ID, bool) {
	if len(p.uploadCandidates) == 0 {
		return "", false
	}
	return p.uploadCandidates[(p.sequence.Add(1)-1)%uint64(len(p.uploadCandidates))], true
}
