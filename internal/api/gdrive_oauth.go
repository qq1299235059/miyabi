package api

import (
	"html"
	"net/http"

	"github.com/gin-gonic/gin"
)

func gdriveOAuthCallbackHandler(drive DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		state := c.Query("state")
		code := c.Query("code")
		authError := c.Query("error")
		if drive == nil {
			writeOAuthPage(c, http.StatusServiceUnavailable, "Google Drive 登录不可用")
			return
		}
		if err := drive.CompleteGDriveOAuth(c.Request.Context(), state, code, authError); err != nil {
			writeOAuthPage(c, http.StatusBadRequest, "Google Drive 授权失败，请回到 Miyabi 重新登录。")
			return
		}
		if authError != "" {
			writeOAuthPage(c, http.StatusOK, "已取消 Google Drive 授权，可以关闭此页。")
			return
		}
		writeOAuthPage(c, http.StatusOK, "Google Drive 授权完成，请回到 Miyabi。")
	}
}

func writeOAuthPage(c *gin.Context, status int, message string) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.String(status, "<!doctype html><meta charset=\"utf-8\"><title>Google Drive</title><p>"+html.EscapeString(message)+"</p>")
}
