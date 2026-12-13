package config

import (
	"crypto/rand"
	"strings"
	"testing"
)

func TestLoadSMTP(t *testing.T) {
	const sender = "sender@example.test"
	const address = "smtp.example.test:465"
	secret := rand.Text()
	label := strings.Repeat("a", 63)
	maxHost := strings.Repeat(label+".", 3) + label[:61]
	for _, test := range []struct {
		name     string
		settings SMTP
		valid    bool
	}{
		{"disabled", SMTP{}, true},
		{"TLS with credentials", SMTP{address, "tls", sender, "test-login", secret}, true},
		{"STARTTLS", SMTP{"mail:587", "starttls", sender, "", ""}, true},
		{"minimum port", SMTP{"mx-1.example.test.:1", "tls", sender, "", ""}, true},
		{"maximum port", SMTP{"[2001:db8::1]:65535", "tls", sender, "", ""}, true},
		{"IPv4 loopback", SMTP{"127.0.0.1:25", "loopback", sender, "", ""}, true},
		{"IPv6 loopback", SMTP{"[::1]:25", "loopback", sender, "", ""}, true},
		{"missing host", SMTP{":25", "tls", sender, "", ""}, false},
		{"host with whitespace", SMTP{"mail host:25", "tls", sender, "", ""}, false},
		{"host with path", SMTP{"mail.test/path:25", "tls", sender, "", ""}, false},
		{"empty label", SMTP{"mail..test:25", "tls", sender, "", ""}, false},
		{"maximum host and label", SMTP{maxHost + ":25", "tls", sender, "", ""}, true},
		{"host too long", SMTP{maxHost + "a:25", "tls", sender, "", ""}, false},
		{"label too long", SMTP{label + "a.test:25", "tls", sender, "", ""}, false},
		{"label starts with hyphen", SMTP{"-test.example:25", "tls", sender, "", ""}, false},
		{"bracketed name", SMTP{"[mail.test]:25", "tls", sender, "", ""}, false},
		{"malformed IP", SMTP{"192.0.2.300:25", "tls", sender, "", ""}, false},
		{"unbracketed IPv6", SMTP{"::1:25", "tls", sender, "", ""}, false},
		{"missing port", SMTP{"mail.test", "tls", sender, "", ""}, false},
		{"signed port", SMTP{"mail.test:+25", "tls", sender, "", ""}, false},
		{"zero port", SMTP{"mail.test:0", "tls", sender, "", ""}, false},
		{"port overflow", SMTP{"mail.test:65536", "tls", sender, "", ""}, false},
		{"missing sender", SMTP{address, "tls", "", "", ""}, false},
		{"display name", SMTP{address, "tls", "Sender <" + sender + ">", "", ""}, false},
		{"unknown mode", SMTP{address, "plain", sender, "", ""}, false},
		{"username only", SMTP{address, "tls", sender, "test-login", ""}, false},
		{"password only", SMTP{address, "tls", sender, "", secret}, false},
		{"loopback name", SMTP{"localhost:25", "loopback", sender, "", ""}, false},
		{"non-loopback IP", SMTP{"192.0.2.1:25", "loopback", sender, "", ""}, false},
		{"loopback credentials", SMTP{"[::1]:25", "loopback", sender, "test-login", secret}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := test.settings
			t.Setenv("PEBRIL_SMTP_ADDRESS", s.Address)
			t.Setenv("PEBRIL_SMTP_MODE", s.Mode)
			t.Setenv("PEBRIL_SMTP_FROM", s.Sender)
			t.Setenv("PEBRIL_SMTP_USERNAME", s.Username)
			t.Setenv("PEBRIL_SMTP_PASSWORD", s.Password)
			got, err := LoadSMTP(t.TempDir())
			if test.valid {
				if err != nil || got != s {
					t.Fatal("Valid SMTP settings not loaded intact")
				}
				return
			}
			if err == nil || got != (SMTP{}) {
				t.Fatal("Invalid SMTP settings accepted or returned")
			}
			for _, value := range []string{s.Address, s.Sender, s.Username, s.Password} {
				if value != "" && strings.Contains(err.Error(), value) {
					t.Fatal("SMTP error exposed a deployment value")
				}
			}
		})
	}
}
