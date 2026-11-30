package proving

import (
	"errors"
	"math"
)

// PDPVerifier.MAX_FINALITY = INACTIVITY_WINDOW / 2, including on fvm-anvil.
const maxFinality uint64 = 86400 / 2

func add(a, b uint64) uint64 {
	if b > math.MaxUint64-a {
		return math.MaxUint64
	}
	return a + b
}

// nextAction selects work for the current round without reading chain state.
// Activate and Advance still need finality before choosing the next challenge.
func (s datasetState) nextAction(lead uint64) (kind Kind, wake uint64, err error) {
	head := s.view.BlockNumber
	if !s.live || s.leafCount == 0 || s.end != 0 && head >= s.end {
		return "", 0, nil
	}

	if s.Deadline != 0 && !s.proven && s.Challenge != 0 && head <= s.Deadline {
		if s.Range == 0 {
			return "", 0, errors.New("scheduled challenge has no challenge range")
		}
		start, end := s.proofWindow()
		if head < start && start < end && lead <= end-start {
			return "", start, nil
		}
		if head < start || head >= end || lead > end-head {
			// Never replace an unproven, open period based on a prediction.
			if s.end == 0 || s.end > s.Deadline {
				return "", add(s.Deadline, 1), nil
			}
			return "", 0, nil
		}
		return Prove, 0, nil
	}

	if s.queued {
		return "", 0, nil // A removal drain is required before further transitions.
	}
	if s.Deadline == 0 {
		return Activate, 0, nil
	}
	return Advance, 0, nil
}

func (s datasetState) proofWindow() (start, end uint64) {
	// Curio only starts collecting once the head is strictly past the
	// challenge epoch. FWSS accepts the proof at the deadline itself.
	start = max(s.Deadline-s.Window, add(s.Challenge, 1))
	end = s.Deadline
	if s.end != 0 {
		end = min(end, s.end)
	}
	return start, end
}

// deadlineAt implements the listener callback, not the similarly named view
// method: first activation uses the inclusion epoch, reactivation is aligned
// to its lifetime origin, and advancement skips only complete missed periods.
func (s schedule) deadlineAt(epoch uint64) uint64 {
	if s.Deadline == 0 {
		minimum := add(epoch, s.Period)
		if s.Activation == 0 || minimum <= s.Activation {
			return minimum
		}
		if excess := (minimum - s.Activation) % s.Period; excess != 0 {
			return add(minimum, s.Period-excess)
		}
		return minimum
	}
	if epoch <= s.Deadline {
		return add(s.Deadline, s.Period)
	}
	return add(epoch, s.Period-1-(epoch-s.Deadline-1)%s.Period)
}

// deadlineChange is the next head at which simulating the same transition would
// assign a different deadline, except on first activation (where it moves at
// each epoch by design).
func (s schedule) deadlineChange(deadline uint64) uint64 {
	if s.Deadline == 0 {
		return add(deadline-s.Period, 1) // reactivation alignment changes
	}
	return add(deadline, 1)
}

func (s datasetState) chooseTransition(finality, lead uint64) (challenge, deadline, wake uint64, err error) {
	head := s.view.BlockNumber
	latest := add(head, lead)
	if s.end != 0 && latest > s.end {
		return 0, 0, 0, nil
	}
	if s.Deadline != 0 && head <= s.Deadline-s.Period {
		return 0, 0, add(s.Deadline-s.Period, 1), nil
	}
	base, last := s.deadlineAt(head), s.deadlineAt(latest)
	first := s.Deadline == 0 && s.Activation == 0
	if !first && base != last {
		return 0, 0, s.deadlineChange(base), nil
	}
	// Pick an early challenge legal both at simulation and on inclusion. For
	// first activation, use Curio's half-window buffer unless more lead is
	// needed, since the deadline itself is relative to the send's inclusion.
	lower := max(last-s.Window, add(latest, finality), add(head, 1))
	if first {
		lower = max(lower, add(base-s.Window, s.Window/2))
	}
	// The first possible proof lands strictly after the head is past the seed.
	// A freshly activated period has at least one additional epoch of headroom
	// over the simulation's deadline; an existing deadline does not move.
	upper := base - 2
	if first {
		upper++
	}
	if s.end != 0 {
		if s.end < 2 || lower > s.end-2 {
			return 0, 0, 0, nil
		}
		upper = min(upper, s.end-2)
	}
	if lower > upper {
		if first {
			return 0, 0, 0, errors.New("first proving window cannot accommodate inclusion, finality and proof")
		}
		return 0, 0, s.deadlineChange(base), nil
	}
	if lower-head > maxFinality {
		if first {
			return 0, 0, 0, errors.New("first proving challenge exceeds verifier maximum delay")
		}
		return 0, 0, min(lower-maxFinality, s.deadlineChange(base)), nil
	}
	if first {
		return lower, 0, 0, nil
	}
	return lower, base, 0, nil
}

func (s datasetState) checkTransition(e expected, finality uint64) (bool, error) {
	head, challenge := s.view.BlockNumber, e.NextChallenge
	if challenge <= head || challenge-head-1 < finality || s.end != 0 && (s.end < 2 || challenge > s.end-2) {
		return false, nil
	}
	// If a fork brought the head backwards, the exact saved call might not
	// be simulatable yet, even though its intended inclusion is still legal.
	if challenge-head > maxFinality || s.Deadline != 0 && head <= s.Deadline-s.Period {
		return false, errors.New("transition is temporarily before its valid send window")
	}
	base, next := s.deadlineAt(head), s.deadlineAt(add(head, 1))
	if challenge < next-s.Window || e.NextDeadline != 0 && next > e.NextDeadline {
		return false, nil
	}
	if challenge > next || !transitionWindow(base, s.Window, challenge) ||
		e.NextDeadline != 0 && (base != e.NextDeadline || next != e.NextDeadline) {
		return false, errors.New("transition is temporarily before its saved period boundary")
	}
	return true, nil
}

func transitionWindow(deadline, window, challenge uint64) bool {
	return challenge >= deadline-window && challenge <= deadline
}
