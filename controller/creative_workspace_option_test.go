package controller

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreativeWorkspaceOptionRejectsUnsafeURLs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, value := range []string{"javascript:alert(1)", "/studio", "https://user:pass@example.com", "https://user@example.com", "http:example.com", "https://example.com\\@evil.test"} {
		t.Run(value, func(t *testing.T) {
			body, err := common.Marshal(OptionUpdateRequest{Key: "CreativeWorkspaceURL", Value: value})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest("PUT", "/api/option", strings.NewReader(string(body)))
			UpdateOption(ctx)
			var response struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.False(t, response.Success)
			assert.Contains(t, response.Message, "HTTP")
		})
	}
}
