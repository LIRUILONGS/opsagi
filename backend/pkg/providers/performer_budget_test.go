package providers

import (
	"testing"
	"time"

	"opsagi/pkg/providers/pconfig"
)

func TestAgentChainDuration_CommanderGetsLongerThanASpecialist(t *testing.T) {
	if got := agentChainDuration(pconfig.OptionsTypeCommander); got != 15*time.Minute {
		t.Fatalf("commander budget = %s, want 15m", got)
	}
	if got := agentChainDuration(pconfig.OptionsTypeAnalyst); got != 6*time.Minute {
		t.Fatalf("analyst budget = %s, want 6m", got)
	}
}
