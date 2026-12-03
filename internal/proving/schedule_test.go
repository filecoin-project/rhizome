package proving

import (
	"testing"

	"github.com/filecoin-project/rhizome/internal/platform/evm"
)

func TestChooseTransitionUsesInclusionAndListenerAlignment(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		head, activation, old uint64
		challenge, next       uint64
	}{
		{"first activation has an inclusion-relative deadline", 100, 0, 0, 190, 0},
		{"advance after proof before old deadline", 195, 100, 220, 280, 340},
		{"first epoch after a miss does not skip an extra period", 221, 100, 220, 280, 340},
		{"do not issue across the skipped-period boundary", 340, 100, 220, 0, 0},
		{"advance after additional missed period", 341, 100, 220, 400, 460},
		{"reactivation waits at the alignment boundary", 220, 100, 0, 0, 0},
		{"reactivation keeps the lifetime origin", 221, 100, 0, 400, 460},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := datasetState{view: evm.View{BlockNumber: tc.head}, schedule: schedule{Activation: tc.activation, Deadline: tc.old, Period: 120, Window: 60}}
			challenge, next, err := s.chooseTransition(t.Context(), 5, 1)
			if err != nil || challenge != tc.challenge || next != tc.next {
				t.Fatalf("challenge/deadline = %d/%d, %v; want %d/%d", challenge, next, err, tc.challenge, tc.next)
			}
		})
	}
}

func TestActivationCheckExpiresAtLastSendHead(t *testing.T) {
	s := datasetState{schedule: schedule{Period: 120, Window: 60}}
	s.view.BlockNumber = 129
	// Challenge 190 fits a deadline of at most 250. At head 129 the
	// earliest inclusion is 130 (deadline 250), while at head 130 a
	// transaction would be included too late even though simulation passes.
	e := expected{NextChallenge: 190}
	if valid, err := s.checkTransition(e, 5); !valid || err != nil {
		t.Fatalf("last legal send = %v, %v", valid, err)
	}
	s.view.BlockNumber++
	if valid, err := s.checkTransition(e, 5); valid || err != nil {
		t.Fatalf("too-late send = %v, %v", valid, err)
	}
}

func TestProofWindowWaitsForSeedAndDoesNotExceedPaymentEnd(t *testing.T) {
	s := datasetState{schedule: schedule{Activation: 100, Deadline: 220, Period: 120, Window: 60, Challenge: 180}, end: 200}
	if start, end := s.proofWindow(); start != 181 || end != 200 {
		t.Fatalf("proof window = [%d,%d], want [181,200]", start, end)
	}
}

func TestNextActionPreservesOpenChallengeBeforeDrainingRemovals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		head, end uint64
		queued    bool
		kind      Kind
	}{
		{"ended dataset stops at payment end", 195, 195, false, ""},
		{"open challenge waits until the seed is available", 180, 0, true, ""},
		{"open challenge can prove despite queued removals", 195, 0, true, Prove},
		{"too late to prove waits past the deadline", 219, 0, false, ""},
		{"queued removals block advancement after a miss", 221, 0, true, ""},
		{"missed challenge can advance without queued removals", 221, 0, false, Advance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := datasetState{
				schedule:  schedule{Activation: 100, Deadline: 220, Period: 120, Window: 60, Challenge: 180, Range: 1},
				view:      evm.View{BlockNumber: tc.head},
				live:      true,
				queued:    tc.queued,
				leafCount: 1,
				end:       tc.end,
			}
			kind, err := s.nextAction(2)
			if err != nil || kind != tc.kind {
				t.Fatalf("kind = %q, %v; want %q", kind, err, tc.kind)
			}
		})
	}
}
