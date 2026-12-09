package mode

import (
	"errors"
	"testing"
	"time"
)

func ready() Readiness {
	return Readiness{
		AutonomousEnabled:    true,
		KPIsGreen:            true,
		ApprovalChannelReady: true,
		OnCallReady:          true,
		Deadline:             30 * time.Minute,
	}
}

func TestParse_EmptyValue_ReadsAsHitl(t *testing.T) {
	got, err := Parse("")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got != HITL {
		t.Fatalf("Parse(\"\") = %q, want %q", got, HITL)
	}
}

func TestParse_UnknownValue_ReturnsTypedError(t *testing.T) {
	_, err := Parse("sometimes")
	if !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("Parse error = %v, want ErrInvalidMode", err)
	}
}

func TestAdmit_AutonomousRequest_RunsWhenEveryGateIsGreen(t *testing.T) {
	admission, err := Admit(Autonomous, true, ready())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if admission.Effective != Autonomous || admission.Downgraded {
		t.Fatalf("Admit = %+v, want effective autonomous without downgrade", admission)
	}
}

func TestAdmit_AutonomousRequest_DowngradesWhenKPIGateFails(t *testing.T) {
	readiness := ready()
	readiness.KPIsGreen = false

	admission, err := Admit(Autonomous, true, readiness)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if admission.Effective != HITL || !admission.Downgraded {
		t.Fatalf("Admit = %+v, want a hitl downgrade", admission)
	}
	if admission.Reason != ReasonAutonomousGateFailed {
		t.Fatalf("reason = %q, want %q", admission.Reason, ReasonAutonomousGateFailed)
	}
}

func TestAdmit_AutonomousRequest_RefusesDowngradeWhenDisabled(t *testing.T) {
	readiness := ready()
	readiness.KillSwitchActive = true

	_, err := Admit(Autonomous, false, readiness)
	if !errors.Is(err, ErrAutonomousNotReady) {
		t.Fatalf("Admit error = %v, want ErrAutonomousNotReady", err)
	}
}

func TestAdmit_AutonomousDowngrade_RefusesWhenHitlIsNotReady(t *testing.T) {
	readiness := ready()
	readiness.AutonomousEnabled = false
	readiness.OnCallReady = false

	_, err := Admit(Autonomous, true, readiness)
	if !errors.Is(err, ErrHITLNotReady) {
		t.Fatalf("Admit error = %v, want ErrHITLNotReady", err)
	}
}

func TestAdmit_HitlRequest_RefusesWhenApprovalChannelIsMissing(t *testing.T) {
	readiness := ready()
	readiness.ApprovalChannelReady = false

	_, err := Admit(HITL, true, readiness)
	if !errors.Is(err, ErrHITLNotReady) {
		t.Fatalf("Admit error = %v, want ErrHITLNotReady", err)
	}
}

func TestTransitionAllowed_AutonomousToHitl_IsAlwaysAllowed(t *testing.T) {
	if err := TransitionAllowed(Autonomous, HITL, false, false); err != nil {
		t.Fatalf("TransitionAllowed: %v", err)
	}
}

func TestTransitionAllowed_HitlToAutonomous_RequiresOperator(t *testing.T) {
	if err := TransitionAllowed(HITL, Autonomous, false, false); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("TransitionAllowed error = %v, want ErrInvalidTransition", err)
	}
	if err := TransitionAllowed(HITL, Autonomous, true, false); err != nil {
		t.Fatalf("TransitionAllowed with operator: %v", err)
	}
}

func TestTransitionAllowed_TerminalFlow_IsRefused(t *testing.T) {
	if err := TransitionAllowed(Autonomous, HITL, true, true); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("TransitionAllowed error = %v, want ErrInvalidTransition", err)
	}
}
