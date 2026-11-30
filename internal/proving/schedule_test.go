package proving

import (
	"testing"

	"github.com/filecoin-project/rhizome/internal/evm"
)

func TestChooseTransitionUsesInclusionAndListenerAlignment(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		head, activation, old uint64
		challenge, next, wake uint64
	}{
		{"first activation has an inclusion-relative deadline", 100, 0, 0, 190, 0, 0},
		{"advance after proof before old deadline", 195, 100, 220, 280, 340, 0},
		{"first epoch after a miss does not skip an extra period", 221, 100, 220, 280, 340, 0},
		{"do not issue across the skipped-period boundary", 340, 100, 220, 0, 0, 341},
		{"advance after additional missed period", 341, 100, 220, 400, 460, 0},
		{"reactivation waits at the alignment boundary", 220, 100, 0, 0, 0, 221},
		{"reactivation keeps the lifetime origin", 221, 100, 0, 400, 460, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := datasetState{view: evm.View{BlockNumber: tc.head}, schedule: schedule{Activation: tc.activation, Deadline: tc.old, Period: 120, Window: 60}}
			challenge, next, wake, err := s.chooseTransition(5, 1)
			if err != nil || challenge != tc.challenge || next != tc.next || wake != tc.wake {
				t.Fatalf("challenge/deadline/wake = %d/%d/%d, %v; want %d/%d/%d", challenge, next, wake, err, tc.challenge, tc.next, tc.wake)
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
