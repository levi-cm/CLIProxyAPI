package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The execution context starts from context.Background(), so the Gate H
// admission must be carried over for HA refusal accounting.
func TestGetContextWithCancelCarriesHAAdmission(t *testing.T) {
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Clock: clock})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Minute))
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
	admission, errAdmit := client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatal(errAdmit)
	}
	defer admission.Done()

	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(admission.Context())
	handler := &BaseAPIHandler{Cfg: &config.SDKConfig{}}
	ctx, cancel := handler.GetContextWithCancel(nil, ginCtx, context.Background())
	defer cancel()

	attempt := ha.WithEgressAttempt(ctx)
	ha.NoteProxyConnect(attempt, ha.DefaultEgressGateway, nil)
	if !ha.SkipResult(attempt, false, 0, nil) || !admission.NotAdmitted() {
		t.Fatal("execution context does not carry the admission")
	}
}
