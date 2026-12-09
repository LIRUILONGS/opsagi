package controller

import (
	"context"
	"testing"

	"opsagi/pkg/config"
	"opsagi/pkg/database"
	"opsagi/pkg/mode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func autonomousModeConfig() *config.Config {
	return &config.Config{
		FlowDefaultMode:            string(mode.Autonomous),
		FlowAutonomousEnabled:      true,
		FlowAutonomousKPIsGreen:    true,
		FlowApprovalChannelReady:   true,
		FlowOnCallReady:            true,
		FlowDefaultDeadlineMinutes: 30,
	}
}

func createdFlowParams(q *capacityFakeQuerier) database.CreateFlowParams {
	q.mx.Lock()
	defer q.mx.Unlock()

	return q.lastCreate
}

func TestFlows_CreateFlow_DowngradesAutonomousToHITLWhenGatesAreRed(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = &config.Config{
		FlowDefaultMode:            string(mode.Autonomous),
		FlowAutonomousEnabled:      false,
		FlowApprovalChannelReady:   true,
		FlowOnCallReady:            true,
		FlowDefaultDeadlineMinutes: 30,
	}

	flowID, err := fc.CreateFlowWithMode(
		context.Background(), 1, "scan it", "diagnosis", "off", string(mode.Autonomous), true,
		"anthropic", "anthropic", nil,
	)
	require.NoError(t, err)
	require.NotZero(t, flowID)

	params := createdFlowParams(q)
	assert.Equal(t, string(mode.Autonomous), params.RequestedMode)
	assert.Equal(t, string(mode.HITL), params.EffectiveMode)
	assert.Equal(t, mode.ReasonAutonomousGateFailed, params.ModeReason)
}

func TestFlows_CreateFlow_KeepsAutonomousWhenGatesAreGreen(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = autonomousModeConfig()

	flowID, err := fc.CreateFlowWithMode(
		context.Background(), 1, "scan it", "diagnosis", "off", string(mode.Autonomous), true,
		"anthropic", "anthropic", nil,
	)
	require.NoError(t, err)
	require.NotZero(t, flowID)

	params := createdFlowParams(q)
	assert.Equal(t, string(mode.Autonomous), params.RequestedMode)
	assert.Equal(t, string(mode.Autonomous), params.EffectiveMode)
	assert.Empty(t, params.ModeReason)
}

func TestFlows_CreateFlow_UsesAutonomousAsTheDefaultRequestedMode(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = &config.Config{
		FlowDefaultMode:            string(mode.Autonomous),
		FlowAutonomousEnabled:      false,
		FlowApprovalChannelReady:   true,
		FlowOnCallReady:            true,
		FlowDefaultDeadlineMinutes: 30,
	}

	flowID, err := fc.CreateFlow(context.Background(), 1, "scan it", "diagnosis", "off", "anthropic", "anthropic", nil)
	require.NoError(t, err)
	require.NotZero(t, flowID)

	params := createdFlowParams(q)
	assert.Equal(t, string(mode.Autonomous), params.RequestedMode)
	assert.Equal(t, string(mode.HITL), params.EffectiveMode)
	assert.Equal(t, mode.ReasonAutonomousGateFailed, params.ModeReason)
}

func TestFlows_CreateFlow_RefusesAutonomousWithoutDowngrade(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = &config.Config{
		FlowDefaultMode:            string(mode.Autonomous),
		FlowAutonomousEnabled:      false,
		FlowApprovalChannelReady:   true,
		FlowOnCallReady:            true,
		FlowDefaultDeadlineMinutes: 30,
	}

	flowID, err := fc.CreateFlowWithMode(
		context.Background(), 1, "scan it", "diagnosis", "off", string(mode.Autonomous), false,
		"anthropic", "anthropic", nil,
	)

	assert.Zero(t, flowID)
	var createErr *FlowCreateError
	require.ErrorAs(t, err, &createErr)
	assert.Equal(t, mode.ErrAutonomousNotReady.Error(), createErr.Code)
	assert.ErrorIs(t, err, mode.ErrAutonomousNotReady)
	assert.Zero(t, q.creations)
}

func TestFlows_CreateFlow_RecordsAHumanRequestedFlowAsHITL(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = autonomousModeConfig()

	flowID, err := fc.CreateFlowWithMode(
		context.Background(), 1, "scan it", "diagnosis", "off", string(mode.HITL), true,
		"anthropic", "anthropic", nil,
	)
	require.NoError(t, err)
	require.NotZero(t, flowID)

	params := createdFlowParams(q)
	assert.Equal(t, string(mode.HITL), params.RequestedMode)
	assert.Equal(t, string(mode.HITL), params.EffectiveMode)
	assert.Empty(t, params.ModeReason)
}

func TestFlows_CreateFlow_RejectsAnUnknownMode(t *testing.T) {
	t.Setenv("OPSAGI_MAX_ACTIVE_FLOWS", "10")
	q := &capacityFakeQuerier{}
	fc, _ := newCapacityController(t, q)
	fc.cfg = autonomousModeConfig()

	flowID, err := fc.CreateFlowWithMode(
		context.Background(), 1, "scan it", "diagnosis", "off", "automatic", true,
		"anthropic", "anthropic", nil,
	)

	assert.Zero(t, flowID)
	var createErr *FlowCreateError
	require.ErrorAs(t, err, &createErr)
	assert.Equal(t, mode.ErrInvalidMode.Error(), createErr.Code)
	assert.ErrorIs(t, err, mode.ErrInvalidMode)
	assert.Zero(t, q.creations)
}
