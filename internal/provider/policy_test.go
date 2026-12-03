package provider

import "testing"

func TestConfiguredProviderEligibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider Configured
		replica  bool
		upload   bool
	}{
		{"unapproved", Configured{HasCreationEndpoint: true}, false, false},
		{"exception without approval", Configured{AllowApprovedUpload: true, HasCreationEndpoint: true}, false, false},
		{"approved without exception", Configured{Approved: true, HasCreationEndpoint: true}, true, false},
		{"approved exception without endpoint", Configured{Approved: true, AllowApprovedUpload: true}, true, false},
		{"approved exception", Configured{Approved: true, AllowApprovedUpload: true, HasCreationEndpoint: true}, true, true},
		{"endorsed without endpoint", Configured{Endorsed: true}, true, false},
		{"endorsed", Configured{Endorsed: true, HasCreationEndpoint: true}, true, true},
		{"approved and endorsed", Configured{Approved: true, Endorsed: true, HasCreationEndpoint: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var policy Policy
			tc.provider.ID = "provider"
			if got := policy.AddConfigured(tc.provider); got != tc.replica {
				t.Fatalf("eligible for new replicas = %t, want %t", got, tc.replica)
			}
			if got := policy.EligibleReplica(tc.provider.ID); got != tc.replica {
				t.Fatalf("EligibleReplica(%q) = %t, want %t", tc.provider.ID, got, tc.replica)
			}
			if policy.EligibleReplica("unknown") {
				t.Fatal("unknown provider eligible for replicas")
			}
			wantCount := 0
			if tc.replica {
				wantCount = 1
			}
			if got := policy.ConfiguredReplicaCount(); got != wantCount {
				t.Fatalf("configured replica count = %d, want %d", got, wantCount)
			}
			id, ok := policy.SelectUpload()
			if ok != tc.upload || ok && id != tc.provider.ID {
				t.Fatalf("SelectUpload() = %q, %t, want eligibility %t", id, ok, tc.upload)
			}
		})
	}
}

func TestUploadSelectionPrefersEndorsedAndRotatesWithinTier(t *testing.T) {
	before := Configured{ID: "approved-before", Approved: true, AllowApprovedUpload: true, HasCreationEndpoint: true}
	after := Configured{ID: "approved-after", Approved: true, AllowApprovedUpload: true, HasCreationEndpoint: true}
	first := Configured{ID: "endorsed-first", Approved: true, Endorsed: true, HasCreationEndpoint: true}
	second := Configured{ID: "endorsed-second", Endorsed: true, HasCreationEndpoint: true}
	var policy Policy
	for _, c := range []Configured{before, first, second, after} {
		policy.AddConfigured(c)
	}
	if got := policy.ConfiguredReplicaCount(); got != 4 {
		t.Fatalf("configured replica count = %d, want 4", got)
	}
	requireUploadSequence(t, &policy, first.ID, second.ID, first.ID, second.ID)
}

func TestUploadSelectionAfterLossOfEndorsement(t *testing.T) {
	previous := Configured{ID: "previous", Approved: true, Endorsed: true, HasCreationEndpoint: true}
	withoutEndpoint := Configured{ID: "without-endpoint", Endorsed: true}
	fallback := Configured{ID: "fallback", Approved: true, AllowApprovedUpload: true, HasCreationEndpoint: true}
	var before Policy
	for _, c := range []Configured{previous, withoutEndpoint, fallback} {
		before.AddConfigured(c)
	}
	requireUploadSequence(t, &before, previous.ID, previous.ID)

	previous.Endorsed = false
	var after Policy
	for _, c := range []Configured{previous, withoutEndpoint, fallback} {
		after.AddConfigured(c)
	}
	if got := after.ConfiguredReplicaCount(); got != before.ConfiguredReplicaCount() {
		t.Fatalf("loss of endorsement changed configured replica count from %d to %d", before.ConfiguredReplicaCount(), got)
	}
	requireUploadSequence(t, &after, fallback.ID, fallback.ID)

	previous.AllowApprovedUpload = true
	var withException Policy
	for _, c := range []Configured{previous, withoutEndpoint, fallback} {
		withException.AddConfigured(c)
	}
	requireUploadSequence(t, &withException, previous.ID, fallback.ID, previous.ID)
}

func requireUploadSequence(t *testing.T, policy *Policy, wantIDs ...ID) {
	t.Helper()
	for i, want := range wantIDs {
		if got, ok := policy.SelectUpload(); !ok || got != want {
			t.Fatalf("selection %d = %q, %t, want %q", i+1, got, ok, want)
		}
	}
}
