package server

import (
	"embed"
	"github.com/gin-gonic/gin"
	"github.com/kserksi/Pebril/internal/auth"
	"github.com/kserksi/Pebril/internal/config"
	"github.com/kserksi/Pebril/internal/nativeprobe"
	"github.com/kserksi/Pebril/internal/store"
	"github.com/kserksi/Pebril/internal/uploads"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
)

//go:embed web/*
var assets embed.FS

func Handler(version string, manager *config.Manager, database *store.Store, capability nativeprobe.Result) http.Handler {
	authentication, err := auth.New(database)
	if err != nil {
		panic("Cannot initialize authentication")
	}
	return HandlerWithUploads(version, manager, database, capability, authentication, nil)
}
func HandlerWithUploads(version string, manager *config.Manager, database *store.Store, capability nativeprobe.Result, authentication *auth.Service, upload *uploads.Service) http.Handler {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		slog.Error("Recovered HTTP handler panic")
		c.AbortWithStatusJSON(500, gin.H{"error": "Internal server error"})
	}))
	router.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		c.Next()
	})
	router.GET("/healthz", func(c *gin.Context) {
		if !capability.Ready || database.Ping() != nil || (upload == nil && manager.Storage().Backend == "s3" || upload != nil && upload.StorageReady(c.Request.Context()) != nil) {
			c.JSON(503, gin.H{"ready": false})
			return
		}
		c.JSON(200, gin.H{"ready": true})
	})
	router.GET("/api/v1/status", func(c *gin.Context) {
		c.JSON(200, gin.H{"name": "Pebril", "version": version, "stage": "conversion", "config_revision": manager.Snapshot().Revision, "sqlite": database.Backend() == "sqlite" && database.Ping() == nil, "database": gin.H{"backend": database.Backend(), "ready": database.Ping() == nil}, "storage": gin.H{"backend": manager.Storage().Backend, "ready": upload == nil && manager.Storage().Backend == "local" || upload != nil && upload.StorageReady(c.Request.Context()) == nil}, "native": gin.H{"ready": capability.Ready, "libvips_version": capability.VipsVersion, "svg": capability.SVG, "gif": capability.GIF, "avif_enabled": capability.AVIF}})
	})
	accountRoutes(router, authentication, upload)
	if upload != nil {
		privateRoutes(router, upload)
		deletionRoutes(router, authentication, upload)
	}
	files, _ := fs.Sub(assets, "web")
	for _, name := range []string{"index.html", "app.js", "style.css", "export.html", "export.js", "export-zip.js"} {
		name := name
		route := "/" + name
		if name == "index.html" {
			route = "/"
		} else if name == "export.html" {
			route = "/account/export"
		}
		handler := func(c *gin.Context) {
			data, err := fs.ReadFile(files, name)
			if err != nil {
				c.Status(500)
				return
			}
			kind := "text/html; charset=utf-8"
			if name == "app.js" || name == "export.js" || name == "export-zip.js" {
				kind = "text/javascript; charset=utf-8"
			}
			if name == "style.css" {
				kind = "text/css; charset=utf-8"
			}
			c.Data(200, kind, data)
		}
		router.GET(route, handler)
		if name == "index.html" {
			router.GET("/login", handler)
		}
	}
	return router
}
