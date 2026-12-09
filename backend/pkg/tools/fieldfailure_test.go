package tools

import (
	"errors"
	"strings"
	"testing"
)

func TestFieldFailureBreaker_TripsOnTheSecondConsecutiveFailureOfOneField(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	err := errors.New("recommendation.risk=\"severe\" 不在允许的值里：low / medium / high / unknown")

	field, count, tripped := breaker.Record(DiagnosisToolName, err)
	if field != "recommendation.risk" || count != 1 || tripped {
		t.Fatalf("first failure = (%q, %d, %v), want (recommendation.risk, 1, false)", field, count, tripped)
	}

	field, count, tripped = breaker.Record(DiagnosisToolName, err)
	if field != "recommendation.risk" || count != FieldFailureThreshold || !tripped {
		t.Fatalf("second failure = (%q, %d, %v), want (recommendation.risk, 2, true)", field, count, tripped)
	}
	if !breaker.Tripped(DiagnosisToolName) {
		t.Error("breaker did not stay tripped")
	}
}

func TestFieldFailureBreaker_ResetAfterSuccess(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	err := errors.New("evidence[0].source=\"prometheus\" 不在允许的值里")

	breaker.Record(LogFindingToolName, err)
	breaker.Reset(LogFindingToolName)
	_, count, tripped := breaker.Record(LogFindingToolName, err)
	if count != 1 || tripped {
		t.Fatalf("after reset count = %d, tripped = %v, want 1 and false", count, tripped)
	}
}

func TestFieldFailureBreaker_AnotherFieldRestartsTheCount(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	breaker.Record(DiagnosisToolName, errors.New("root_cause 为空"))
	_, count, tripped := breaker.Record(DiagnosisToolName, errors.New("confidence 缺失"))
	if count != 1 || tripped {
		t.Fatalf("different field count = %d, tripped = %v, want 1 and false", count, tripped)
	}
}

func TestFieldFailureBreaker_DoesNotTripOnTransportFailures(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	transport := errors.New("failed to execute handler: 连接目标主机 prod 失败：ssh: handshake failed")

	for i := 0; i < FieldFailureThreshold+2; i++ {
		field, count, tripped := breaker.Record(OpsLogsToolName, transport)
		if field != "" || count != 0 || tripped {
			t.Fatalf("transport failure %d = (%q, %d, %v), want no field-breaker state", i+1, field, count, tripped)
		}
	}

	if breaker.Tripped(OpsLogsToolName) {
		t.Fatal("the breaker tripped on a transport failure and will hide the next real probe")
	}
}

func TestFieldFailureBreaker_StillTripsOnAValidationFailureAfterATransportFailure(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	_, _, _ = breaker.Record(DiagnosisToolName, errors.New("failed to execute handler: 连接目标主机 prod 失败"))
	validation := errors.New("evidence[0].source=\"prometheus\" 不在允许的值里")

	breaker.Record(DiagnosisToolName, validation)
	_, count, tripped := breaker.Record(DiagnosisToolName, validation)
	if count != FieldFailureThreshold || !tripped {
		t.Fatalf("validation after transport = (%d, %v), want (%d, true)", count, tripped, FieldFailureThreshold)
	}
}

func TestFieldFailureBreaker_KeepsEvidenceSubfieldsApart(t *testing.T) {
	breaker := NewFieldFailureBreaker()
	breaker.Record(DiagnosisToolName, errors.New("evidence[0].source=\"ops_system\" 不在允许的值里"))

	field, count, tripped := breaker.Record(DiagnosisToolName, errors.New("evidence[1].query 为空"))
	if field != "evidence.query" || count != 1 || tripped {
		t.Fatalf("second field = (%q, %d, %v), want (evidence.query, 1, false)", field, count, tripped)
	}

	field, count, tripped = breaker.Record(DiagnosisToolName, errors.New("evidence[2].query 为空"))
	if field != "evidence.query" || count != FieldFailureThreshold || !tripped {
		t.Fatalf("third failure = (%q, %d, %v), want (evidence.query, 2, true)", field, count, tripped)
	}
}

func TestFieldFailureAnswer_NamesTheFieldAndTheMinimalShape(t *testing.T) {
	answer := fieldFailureAnswer(DiagnosisToolName, "recommendation.risk", 2, errors.New("bad risk"))
	for _, want := range []string{"recommendation.risk", "连续失败 2 次", "root_cause=无法定位", "needs_human=true"} {
		if !strings.Contains(answer, want) {
			t.Errorf("answer %q does not contain %q", answer, want)
		}
	}
}
