package config

import (
	"errors"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type SMTP struct {
	Address  string
	Mode     string
	Sender   string
	Username string
	Password string
}

// LoadSMTP reads the restart-scoped outgoing mail settings.
func LoadSMTP(root string) (SMTP, error) {
	path := filepath.Join(root, ".env")
	env, err := godotenv.Read(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SMTP{}, errors.New("Cannot read SMTP deployment settings")
	}
	if env["PEBRIL_SMTP_PASSWORD"] != "" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			return SMTP{}, errors.New("SMTP credential file must be private to the service user")
		}
	}
	value := func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		return env[key]
	}
	result := SMTP{
		Address: value("PEBRIL_SMTP_ADDRESS"), Mode: value("PEBRIL_SMTP_MODE"),
		Sender: value("PEBRIL_SMTP_FROM"), Username: value("PEBRIL_SMTP_USERNAME"),
		Password: value("PEBRIL_SMTP_PASSWORD"),
	}
	if result == (SMTP{}) {
		return result, nil
	}
	host, port, err := net.SplitHostPort(result.Address)
	number, numberErr := strconv.Atoi(port)
	if err != nil || numberErr != nil || host == "" || number < 1 || number > 65535 {
		return SMTP{}, errors.New("PEBRIL_SMTP_ADDRESS must specify a server and port")
	}
	sender, err := mail.ParseAddress(result.Sender)
	if err != nil || sender.Address != result.Sender || len(result.Sender) > 254 || strings.ContainsAny(result.Sender, "\r\n") {
		return SMTP{}, errors.New("PEBRIL_SMTP_FROM must specify a single bare mailbox address")
	}
	if (result.Username == "") != (result.Password == "") {
		return SMTP{}, errors.New("Supply both SMTP username and password when authenticating")
	}
	switch result.Mode {
	case "tls", "starttls":
	case "loopback":
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() || result.Username != "" {
			return SMTP{}, errors.New("SMTP loopback mode requires a loopback IP and no credentials")
		}
	default:
		return SMTP{}, errors.New("PEBRIL_SMTP_MODE must be tls, starttls, or loopback")
	}
	return result, nil
}
