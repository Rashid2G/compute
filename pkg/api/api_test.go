package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Rashid2G/compute/pkg/model"
)

func TestAPIErrorHTTPStatus(t *testing.T) {
	cases := []struct {
		code string
		want int
	}{
		{ErrCodeBadRequest, http.StatusBadRequest},
		{ErrCodeUnauthenticated, http.StatusUnauthorized},
		{ErrCodePermissionDenied, http.StatusForbidden},
		{ErrCodeQuotaExceeded, http.StatusForbidden},
		{ErrCodeResourceLimitExceeded, http.StatusForbidden},
		{ErrCodeNotFound, http.StatusNotFound},
		{ErrCodeConflict, http.StatusConflict},
		{ErrCodePreconditionFailed, http.StatusPreconditionFailed},
		{ErrCodeRateLimited, http.StatusTooManyRequests},
		{ErrCodeTimeout, http.StatusGatewayTimeout},
		{ErrCodeServiceUnavailable, http.StatusServiceUnavailable},
		{ErrCodeInternalError, http.StatusInternalServerError},
	}

	for _, tc := range cases {
		err := NewAPIError(tc.code, "msg", "trace-1")
		if got := err.HTTPStatus(); got != tc.want {
			t.Errorf("code %q: got status %d, want %d", tc.code, got, tc.want)
		}
	}

	conflict := NewConflictError("stale rv", 42, "t2")
	if conflict.ResourceVersion != 42 || conflict.HTTPStatus() != http.StatusConflict {
		t.Fatalf("unexpected conflict error: %+v", conflict)
	}

	quota := NewQuotaError("memory_mb", 1024, 900, 256, "t3")
	if quota.Code != ErrCodeQuotaExceeded || quota.Details["limit"] != int64(1024) {
		t.Fatalf("unexpected quota error: %+v", quota)
	}

	var nilErr *APIError
	if nilErr.Error() != "" {
		t.Fatalf("(*APIError)(nil).Error() = %q, want empty", nilErr.Error())
	}
	if nilErr.HTTPStatus() != http.StatusInternalServerError {
		t.Fatalf("(*APIError)(nil).HTTPStatus() = %d, want 500", nilErr.HTTPStatus())
	}
}

func TestSandboxListJSONRoundTrip(t *testing.T) {
	orig := SandboxList{
		Items: []model.Sandbox{
			{
				ObjectMeta: model.ObjectMeta{
					ID:              "sbx-1",
					Name:            "dev",
					TenantID:        "ten-1",
					Generation:      2,
					ResourceVersion: 15,
				},
				Spec: model.SandboxSpec{
					DesiredState: model.DesiredStateRunning,
					Runtime:      model.RuntimeFirecracker,
					ImageRef:     "ubuntu-24.04",
					Resources: model.ResourceRequirements{
						Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 512, DiskMB: 4096},
						Limits:   model.ResourceVector{MilliVCPU: 2000, MemoryMB: 1024, DiskMB: 8192},
					},
				},
			},
		},
		ResourceVersion: 15,
		Total:           1,
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal SandboxList: %v", err)
	}

	var decoded SandboxList
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal SandboxList: %v", err)
	}
	if decoded.ResourceVersion != 15 || decoded.Total != 1 || len(decoded.Items) != 1 {
		t.Fatalf("unexpected decoded list: %+v", decoded)
	}
	if decoded.Items[0].ID != "sbx-1" || decoded.Items[0].Spec.Runtime != model.RuntimeFirecracker {
		t.Fatalf("unexpected decoded sandbox: %+v", decoded.Items[0])
	}
}
