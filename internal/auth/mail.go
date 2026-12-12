package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strings"
	"time"

	"github.com/kserksi/Pebril/internal/config"
)

type Mailer interface {
	Send(ctx context.Context, address, subject, body string) error
}

type smtpMailer struct {
	settings config.SMTP
	active   chan struct{}
}

func NewSMTPMailer(settings config.SMTP) Mailer {
	if settings.Address == "" {
		return nil
	}
	return smtpMailer{settings: settings, active: make(chan struct{}, 4)}
}

var ErrMailDelivery = errors.New("Cannot deliver email. Try again later")
var ErrMailUnavailable = errors.New("Outgoing email is unavailable. Ask the administrator to configure it")

func (m smtpMailer) Send(ctx context.Context, address, subject, body string) error {
	if strings.ContainsAny(address, "\r\n") {
		return ErrMailDelivery
	}
	select {
	case m.active <- struct{}{}:
		defer func() { <-m.active }()
	default:
		return ErrMailDelivery
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	host, _, err := net.SplitHostPort(m.settings.Address)
	if err != nil {
		return ErrMailDelivery
	}
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	dialer := &net.Dialer{}
	if m.settings.Mode == "tls" {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", m.settings.Address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", m.settings.Address)
	}
	if err != nil {
		return ErrMailDelivery
	}
	defer conn.Close()
	cancelIO := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer cancelIO()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return ErrMailDelivery
	}
	defer client.Close()
	if m.settings.Mode == "starttls" {
		if err := client.StartTLS(tlsConfig); err != nil {
			return ErrMailDelivery
		}
	}
	if m.settings.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", m.settings.Username, m.settings.Password, host)); err != nil {
			return ErrMailDelivery
		}
	}
	if err := client.Mail(m.settings.Sender); err != nil {
		return ErrMailDelivery
	}
	if err := client.Rcpt(address); err != nil {
		return ErrMailDelivery
	}
	writer, err := client.Data()
	if err != nil {
		return ErrMailDelivery
	}
	headers := "From: " + m.settings.Sender + "\r\nTo: " + address + "\r\nSubject: " +
		mime.QEncoding.Encode("utf-8", subject) + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"
	if _, err := io.WriteString(writer, headers); err != nil {
		return ErrMailDelivery
	}
	text := quotedprintable.NewWriter(writer)
	if _, err := io.WriteString(text, body); err != nil {
		return ErrMailDelivery
	}
	if err := text.Close(); err != nil {
		return ErrMailDelivery
	}
	if err := writer.Close(); err != nil {
		return ErrMailDelivery
	}
	return nil // DATA was accepted; a later connection error does not undo delivery.
}
