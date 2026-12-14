package streamwriter

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentErrorTypes(t *testing.T) {
	for code, typ := range map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 429: "rate_limit_error", 503: "server_error"} {
		data, err := json.Marshal(OpenAIError(errors.New("message"), code))
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"error":{"code":%d,"message":"message","type":"%s"}}`, code, typ), string(data))
	}
}
