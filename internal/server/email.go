package server

import (
	"errors"
	"net"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/kserksi/Pebril/internal/auth"
)

func emailError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	message := "Email operation failed"
	switch {
	case errors.Is(err, auth.ErrEmailInput), errors.Is(err, auth.ErrInput), errors.Is(err, auth.ErrEmailCode):
		status, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, auth.ErrCredentials):
		status, message = http.StatusUnauthorized, err.Error()
	case errors.Is(err, auth.ErrEmailLimit):
		status, message = http.StatusTooManyRequests, err.Error()
	case errors.Is(err, auth.ErrEmailUsed), errors.Is(err, auth.ErrEmailPrimary), errors.Is(err, auth.ErrUsernameTaken), errors.Is(err, auth.ErrNotInitialized):
		status, message = http.StatusConflict, err.Error()
	case errors.Is(err, auth.ErrMailUnavailable), errors.Is(err, auth.ErrMailDelivery):
		status, message = http.StatusServiceUnavailable, err.Error()
	}
	c.JSON(status, gin.H{"error": message})
}

func emailRoutes(router *gin.Engine, service *auth.Service) {
	router.GET("/api/v1/account/emails", requireSession(service, false, func(session auth.Session, c *gin.Context) {
		emails, err := service.Emails(session)
		if err != nil {
			emailError(c, err)
			return
		}
		c.JSON(200, gin.H{"emails": emails})
	}))

	for _, purpose := range []string{auth.EmailRegister, auth.EmailRecover, auth.EmailPassword, auth.EmailBindPrimary, auth.EmailChangePrimary, auth.EmailAddAuxiliary} {
		wrap := func(next func(*auth.Session, *gin.Context)) gin.HandlerFunc {
			if purpose == auth.EmailRegister || purpose == auth.EmailRecover {
				return func(c *gin.Context) {
					if c.GetHeader("Authorization") != "" || !sameOrigin(c) {
						c.JSON(403, gin.H{"error": "Use the official same-origin web flow"})
						return
					}
					next(nil, c)
				}
			}
			return requireSession(service, true, func(session auth.Session, c *gin.Context) { next(&session, c) })
		}
		start := wrap(func(session *auth.Session, c *gin.Context) {
			var username, address string
			if !accountBody(c, map[string]any{"username": &username, "email": &address}, false) {
				emailError(c, auth.ErrEmailInput)
				return
			}
			remote, _, err := net.SplitHostPort(c.Request.RemoteAddr)
			if err != nil {
				remote = c.Request.RemoteAddr
			}
			ctx, cancel := mailOperation(c)
			defer cancel()
			challenge, secondCode, err := service.StartEmail(ctx, purpose, username, address, remote, session)
			if err != nil {
				emailError(c, err)
				return
			}
			c.JSON(200, gin.H{"challenge": challenge, "second_code": secondCode})
		})
		finish := wrap(func(session *auth.Session, c *gin.Context) {
			var challenge, code, secondCode, password string
			if !accountBody(c, map[string]any{"challenge": &challenge, "code": &code, "second_code": &secondCode, "password": &password}, false) {
				emailError(c, auth.ErrEmailInput)
				return
			}
			username, err := service.FinishEmail(c.Request.Context(), purpose, challenge, code, secondCode, password, session)
			if err != nil {
				emailError(c, err)
				return
			}
			switch purpose {
			case auth.EmailRegister:
				newSession, err := service.Login(username, password)
				if err != nil {
					emailError(c, err)
					return
				}
				setAccountCookie(c, newSession)
				c.JSON(200, gin.H{"user": newSession.User, "csrf": newSession.CSRF})
			case auth.EmailPassword:
				clearAccountCookie(c)
				c.JSON(200, gin.H{"password_changed": true})
			default:
				c.JSON(200, gin.H{"verified": true})
			}
		})
		router.POST("/api/v1/email/"+purpose+"/start", start)
		if purpose == auth.EmailRegister {
			router.POST("/api/v1/register", finish)
		} else {
			router.POST("/api/v1/email/"+purpose+"/finish", finish)
		}
	}
}
