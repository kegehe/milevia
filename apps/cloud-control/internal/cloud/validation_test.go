package cloud

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Malformed-but-valid JSON request bodies must be answered with 400 and an
// error message, not an empty 200 that clients report as an invalid response.
func TestInvalidRequestFieldsReturn400(t *testing.T) {
	for _, test := range []struct {
		name    string
		target  string
		body    string
		headers map[string]string
	}{
		{
			name:   "create pairing without instanceId",
			target: "/v1/pairings",
			body:   `{}`,
			headers: map[string]string{
				"Authorization": "Bearer desktop-user-token",
			},
		},
		{
			name:   "claim pairing by code with short code",
			target: "/v1/pairings/claim",
			body:   `{"code":"123"}`,
		},
		{
			name:   "claim pairing by id with short code",
			target: "/v1/pairings/pairing-1/claim",
			body:   `{"code":"123"}`,
		},
		{
			name:   "create command without type",
			target: "/v1/instances/pc-1/commands",
			body:   `{"type":""}`,
			headers: map[string]string{
				"Authorization":   "Bearer desktop-user-token",
				"Idempotency-Key": "cmd-1",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &Server{config: Config{UserToken: "desktop-user-token", AppURL: "https://app.example.com"}}
			request := httptest.NewRequest(http.MethodPost, test.target, strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			for key, value := range test.headers {
				request.Header.Set(key, value)
			}
			recorder := httptest.NewRecorder()
			s.Handler().ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
			var payload struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("response is not JSON: %v: %s", err, recorder.Body.String())
			}
			if strings.TrimSpace(payload.Error) == "" {
				t.Fatalf("response has no error message: %s", recorder.Body.String())
			}
		})
	}
}
