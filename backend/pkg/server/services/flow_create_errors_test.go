package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"opsagi/pkg/controller"

	"github.com/gin-gonic/gin"
)

func TestFlowCreateHTTPMappingFor_MapsEveryStableCode(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantRetry  time.Duration
	}{
		{
			name:       "active flow limit",
			err:        &controller.FlowCreateError{Code: controller.CodeFlowCapacityExceeded},
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "Flows.CapacityExceeded",
			wantRetry:  30 * time.Second,
		},
		{
			name:       "capacity check unavailable",
			err:        &controller.FlowCreateError{Code: controller.CodeFlowCapacityCheck},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "Flows.CapacityUnavailable",
			wantRetry:  15 * time.Second,
		},
		{
			name:       "idempotency conflict",
			err:        &controller.FlowCreateError{Code: controller.CodeFlowIdempotency},
			wantStatus: http.StatusConflict,
			wantCode:   "Flows.IdempotencyConflict",
			wantRetry:  0,
		},
		{
			name:       "reservation failed",
			err:        &controller.FlowCreateError{Code: controller.CodeFlowReservationFailed},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "Flows.CreateFailed",
			wantRetry:  10 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapping, ok := flowCreateHTTPMappingFor(fmt.Errorf("create flow: %w", tt.err))
			if !ok {
				t.Fatal("a typed flow create error was not mapped")
			}
			if got := mapping.response.HttpCode(); got != tt.wantStatus {
				t.Errorf("status = %d, want %d", got, tt.wantStatus)
			}
			if got := mapping.response.Code(); got != tt.wantCode {
				t.Errorf("code = %q, want %q", got, tt.wantCode)
			}
			if got := mapping.retryAfter; got != tt.wantRetry {
				t.Errorf("retryAfter = %s, want %s", got, tt.wantRetry)
			}
		})
	}
}

func TestFlowCreateHTTPMappingFor_LeavesOtherErrorsForTheGenericHandler(t *testing.T) {
	if _, ok := flowCreateHTTPMappingFor(errors.New("database is down")); ok {
		t.Fatal("an untyped error was mapped as a flow create failure")
	}
}

func TestFlowCreateGQLMappingFor_KeepsTheStableCode(t *testing.T) {
	for _, code := range []string{
		controller.CodeFlowCapacityExceeded,
		controller.CodeFlowCapacityCheck,
		controller.CodeFlowIdempotency,
		controller.CodeFlowReservationFailed,
	} {
		message, gotCode, ok := flowCreateGQLMappingFor(fmt.Errorf("create flow: %w", &controller.FlowCreateError{Code: code}))
		if !ok {
			t.Fatalf("%s was not mapped", code)
		}
		if gotCode != code {
			t.Errorf("code = %q, want %q", gotCode, code)
		}
		if message == "" {
			t.Errorf("%s mapped to an empty message", code)
		}
	}
}

func TestFlowCreateGQLCodeIsRetryable_OnlyCapacityCodesAreMarked(t *testing.T) {
	for code, want := range map[string]bool{
		controller.CodeFlowCapacityExceeded:  true,
		controller.CodeFlowCapacityCheck:     true,
		controller.CodeFlowIdempotency:       false,
		controller.CodeFlowReservationFailed: false,
	} {
		if got := flowCreateGQLCodeIsRetryable(code); got != want {
			t.Errorf("retryable(%s) = %v, want %v", code, got, want)
		}
	}
}

func TestRespondFlowCreateError_WritesRetryAfterAndAStableCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/flows/", nil)

	handled := respondFlowCreateError(c, &controller.FlowCreateError{Code: controller.CodeFlowCapacityExceeded})

	if !handled {
		t.Fatal("the typed capacity error was not handled")
	}
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusTooManyRequests)
	}
	if got := recorder.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, want 30", got)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body is not JSON: %v", err)
	}
	if body.Code != "Flows.CapacityExceeded" {
		t.Errorf("body code = %q, want Flows.CapacityExceeded", body.Code)
	}
}

func TestRespondFlowCreateError_LeavesOtherErrorsAlone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/flows/", nil)

	if respondFlowCreateError(c, errors.New("database is down")) {
		t.Fatal("an untyped error was written by the flow-specific handler")
	}
	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want the recorder untouched", recorder.Code)
	}
}
