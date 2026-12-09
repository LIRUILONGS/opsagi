// Package mode separates the operating mode a caller asked for from the one a
// flow is allowed to run in. A request that cannot meet the autonomous gates
// degrades to human-in-the-loop instead of starting unsupervised.
package mode

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Mode is the operating mode recorded on a flow.
type Mode string

const (
	// HITL keeps an operator in the loop at approval and low-confidence gates.
	HITL Mode = "hitl"
	// Autonomous runs within the policy envelope and degrades on its own when
	// it leaves that envelope.
	Autonomous Mode = "autonomous"
)

const (
	// ReasonAutonomousGateFailed is stored on a flow that asked for autonomous
	// execution but was admitted as HITL.
	ReasonAutonomousGateFailed = "AUTONOMOUS_GATE_FAILED"
)

var (
	ErrInvalidMode        = errors.New("INVALID_FLOW_MODE")
	ErrAutonomousNotReady = errors.New("AUTONOMOUS_NOT_READY")
	ErrHITLNotReady       = errors.New("HITL_NOT_READY")
	ErrInvalidTransition  = errors.New("INVALID_MODE_TRANSITION")
)

// Parse validates a requested or stored mode. An empty value is HITL because a
// row written before the column existed must not become autonomous by accident.
func Parse(value string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(value))) {
	case HITL, "":
		return HITL, nil
	case Autonomous:
		return Autonomous, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidMode, value)
	}
}

// Readiness is the deployment-level state that decides whether a mode may run.
// The gates are intentionally coarse: the controller records the result, while
// the release pipeline owns the evidence that flips them.
type Readiness struct {
	AutonomousEnabled    bool
	KillSwitchActive     bool
	KPIsGreen            bool
	ApprovalChannelReady bool
	OnCallReady          bool
	MaxWriteActions      int
	Deadline             time.Duration
}

// Admission is the persisted outcome of the mode gate.
type Admission struct {
	Requested  Mode
	Effective  Mode
	Reason     string
	Downgraded bool
}

// Admit decides the effective mode. Autonomous never runs when a gate is red;
// with downgrade allowed the flow becomes HITL, otherwise creation fails. A
// downgrade is still subject to the HITL gates, so a flow cannot land in a
// queue nobody is watching.
func Admit(requested Mode, allowDowngrade bool, readiness Readiness) (Admission, error) {
	switch requested {
	case HITL:
		if blockers := hitlBlockers(readiness); len(blockers) > 0 {
			return Admission{}, fmt.Errorf("%w: %s", ErrHITLNotReady, strings.Join(blockers, ", "))
		}

		return Admission{Requested: requested, Effective: HITL}, nil
	case Autonomous:
		if blockers := autonomousBlockers(readiness); len(blockers) == 0 {
			return Admission{Requested: requested, Effective: Autonomous}, nil
		} else if !allowDowngrade {
			return Admission{}, fmt.Errorf("%w: %s", ErrAutonomousNotReady, strings.Join(blockers, ", "))
		}

		if blockers := hitlBlockers(readiness); len(blockers) > 0 {
			return Admission{}, fmt.Errorf("%w: autonomous gates failed and %s", ErrHITLNotReady, strings.Join(blockers, ", "))
		}

		return Admission{
			Requested:  requested,
			Effective:  HITL,
			Reason:     ReasonAutonomousGateFailed,
			Downgraded: true,
		}, nil
	default:
		return Admission{}, fmt.Errorf("%w: %q", ErrInvalidMode, requested)
	}
}

func hitlBlockers(readiness Readiness) []string {
	var blockers []string
	if !readiness.ApprovalChannelReady {
		blockers = append(blockers, "approval channel is not ready")
	}
	if !readiness.OnCallReady {
		blockers = append(blockers, "no on-call owner")
	}
	if readiness.Deadline <= 0 {
		blockers = append(blockers, "deadline is missing")
	}

	return blockers
}

func autonomousBlockers(readiness Readiness) []string {
	blockers := hitlBlockers(readiness)
	if !readiness.AutonomousEnabled {
		blockers = append(blockers, "autonomous execution is not enabled")
	}
	if readiness.KillSwitchActive {
		blockers = append(blockers, "kill switch is active")
	}
	if !readiness.KPIsGreen {
		blockers = append(blockers, "release gates are not green")
	}
	if readiness.MaxWriteActions != 0 {
		blockers = append(blockers, "autonomous write actions must be zero")
	}

	return blockers
}

// TransitionAllowed applies the direction rules: autonomous may fall back to
// HITL at any time, while the reverse needs an explicit operator action and a
// fresh admission. Terminal flows cannot switch at all.
func TransitionAllowed(from, to Mode, operatorApproved, terminal bool) error {
	if terminal {
		return fmt.Errorf("%w: flow is terminal", ErrInvalidTransition)
	}
	if from == to {
		return nil
	}
	if from == Autonomous && to == HITL {
		return nil
	}
	if from == HITL && to == Autonomous && operatorApproved {
		return nil
	}

	return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
}
