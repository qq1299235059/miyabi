package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

type oauthStub struct {
	DriveManager
	state string
	code  string
}

func (stub *oauthStub) CompleteGDriveOAuth(_ context.Context, state, code, _ string) error {
	stub.state = state
	stub.code = code
	return nil
}

func TestGDriveOAuthCallbackExchangesCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &oauthStub{}
	router := gin.New()
	router.Use(errorMiddleware(slog.New(slog.NewTextHandler(io.Discard, nil))))
	router.GET("/callback", gdriveOAuthCallbackHandler(stub))

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/callback?state=login-state&code=auth-code", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if stub.state != "login-state" || stub.code != "auth-code" {
		t.Fatalf("callback = %q %q", stub.state, stub.code)
	}
}
