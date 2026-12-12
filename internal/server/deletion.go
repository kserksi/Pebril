package server

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kserksi/Pebril/internal/auth"
	"github.com/kserksi/Pebril/internal/objectstore"
	"github.com/kserksi/Pebril/internal/store"
	"github.com/kserksi/Pebril/internal/uploads"
)

const exportCookie = "pebril_export"
const exportAPI = "/api/v1/deletion-export"

func deletionRoutes(router *gin.Engine, service *auth.Service, upload *uploads.Service) {
	router.DELETE("/api/v1/users/:id/account", requireSession(service, true, func(session auth.Session, c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.Status(http.StatusNotFound)
			return
		}
		if err = upload.DeleteAccount(session.User.ID, id); err != nil {
			exportError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}))
	router.POST("/api/v1/users/:id/account/restore", requireSession(service, true, func(session auth.Session, c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.Status(http.StatusNotFound)
			return
		}
		if err = service.DB.RestoreAccount(session.User.ID, id, time.Now()); err != nil {
			exportError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}))
	router.POST(exportAPI+"/login", func(c *gin.Context) {
		if c.GetHeader("Authorization") != "" || !sameOrigin(c) {
			c.Status(http.StatusForbidden)
			return
		}
		var username, password string
		if !accountBody(c, map[string]any{"username": &username, "password": &password}, true) {
			c.Status(http.StatusBadRequest)
			return
		}
		token, grant, err := service.LoginExport(username, password, time.Now())
		if err != nil {
			if errors.Is(err, auth.ErrCredentials) || errors.Is(err, store.ErrExportUnavailable) {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid export credentials or export window closed"})
			} else {
				exportError(c, err)
			}
			return
		}
		origin, _ := url.Parse(c.GetHeader("Origin"))
		http.SetCookie(c.Writer, &http.Cookie{Name: exportCookie, Value: token, Path: exportAPI, Expires: time.UnixMilli(grant.Expires), Secure: c.Request.TLS != nil || origin.Scheme == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		c.JSON(http.StatusOK, gin.H{"csrf": grant.CSRF, "expires_at": grant.Expires})
	})

	group := router.Group(exportAPI)
	group.Use(func(c *gin.Context) {
		token, err := c.Cookie(exportCookie)
		if err != nil || len(token) != 43 || c.GetHeader("Authorization") != "" {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		grant, remaining, err := service.DB.ExportSession(c.Request.Context(), auth.Digest(token), time.Now())
		if err != nil {
			if errors.Is(err, store.ErrExportUnavailable) {
				c.AbortWithStatus(http.StatusUnauthorized)
			} else {
				exportError(c, err)
				c.Abort()
			}
			return
		}
		if c.Request.Method != http.MethodGet && (!sameOrigin(c) || !auth.CheckCSRF(c.GetHeader("X-CSRF-Token"), grant.CSRF)) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Set("exportGrant", grant)
		c.Set("exportRemaining", remaining)
	})
	group.GET("", func(c *gin.Context) {
		g := c.MustGet("exportGrant").(store.ExportSession)
		c.JSON(http.StatusOK, gin.H{"csrf": g.CSRF, "expires_at": g.Expires, "remaining": c.MustGet("exportRemaining")})
	})
	group.POST("/attempts", func(c *gin.Context) {
		id, files, err := service.DB.StartExport(c.MustGet("exportGrant").(store.ExportSession), time.Now())
		if err != nil {
			exportError(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"id": id, "files": files})
	})
	for _, route := range []struct {
		method, path string
		success      bool
	}{
		{http.MethodPost, "/attempts/:attempt/complete", true},
		{http.MethodDelete, "/attempts/:attempt", false},
	} {
		group.Handle(route.method, route.path, func(c *gin.Context) {
			remaining, err := service.DB.EndExport(c.MustGet("exportGrant").(store.ExportSession), c.Param("attempt"), route.success, time.Now())
			if err != nil {
				exportError(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"remaining": remaining})
		})
	}
	group.GET("/attempts/:attempt/files/:image", func(c *gin.Context) {
		g := c.MustGet("exportGrant").(store.ExportSession)
		ref, f, err := upload.OpenExport(c.Request.Context(), g, c.Param("attempt"), c.Param("image"))
		if err != nil {
			exportError(c, err)
			return
		}
		defer f.Close()
		c.Header("Content-Type", "application/octet-stream")
		c.Header("Content-Length", strconv.FormatInt(ref.Bytes, 10))
		c.Header("Content-Disposition", "attachment")
		c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
		writer := exportWriter{ResponseWriter: c.Writer, deadline: time.UnixMilli(g.Expires)}
		_, _ = io.CopyN(writer, f, ref.Bytes)
	})
}

type exportWriter struct {
	gin.ResponseWriter
	deadline time.Time
}

func (w exportWriter) Write(p []byte) (int, error) {
	now := time.Now()
	if !now.Before(w.deadline) {
		return 0, store.ErrExportUnavailable
	}
	controller := http.NewResponseController(w.ResponseWriter)
	limit := now.Add(15 * time.Second)
	if w.deadline.Before(limit) {
		limit = w.deadline
	}
	_ = controller.SetWriteDeadline(limit)
	return w.ResponseWriter.Write(p)
}

func exportError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	message := "Account lifecycle operation failed"
	switch {
	case errors.Is(err, store.ErrAccountPermission):
		status, message = http.StatusForbidden, err.Error()
	case errors.Is(err, store.ErrAccountNotFound), errors.Is(err, sql.ErrNoRows), errors.Is(err, os.ErrNotExist), errors.Is(err, store.ErrExportUnavailable):
		status, message = http.StatusNotFound, "Account or export not available"
	case errors.Is(err, store.ErrExportBusy), errors.Is(err, store.ErrExportLimit):
		status, message = http.StatusConflict, err.Error()
	case errors.Is(err, objectstore.ErrUnavailable):
		status, message = http.StatusServiceUnavailable, "Image storage is unavailable"
	}
	c.JSON(status, gin.H{"error": message})
}
