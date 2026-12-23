package main

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type email struct {
	// Whether the connection was encrypted.
	tls      bool
	username string
	password string
	to       []string
	subject  string

	contentType string
	body        string
}

// smtpServer is a minimal SMTP server that supports PLAIN authentication, STARTTLS and implicit TLS.
type smtpServer struct {
	// Guards authError, which tests change while the server runs.
	mu   sync.Mutex
	addr string
	// If set, authentication fails with this message.
	authError string
	received  chan email

	tlsConfig *tls.Config
	// A recipient to refuse.
	reject string
}

func startSMTPServer(t *testing.T, implicitTLS bool) *smtpServer {
	t.Helper()

	// Borrow the certificate that httptest generates for 127.0.0.1, and make apprise trust it.
	certSrv := httptest.NewTLSServer(nil)
	t.Cleanup(certSrv.Close)
	certFile := filepath.Join(t.TempDir(), "cert.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certSrv.Certificate().Raw})
	if err := os.WriteFile(certFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	s := &smtpServer{
		addr:      l.Addr().String(),
		received:  make(chan email, 10),
		tlsConfig: &tls.Config{Certificates: certSrv.TLS.Certificates},
	}
	if implicitTLS {
		l = tls.NewListener(l, s.tlsConfig)
	}

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, implicitTLS)
		}
	}()

	return s
}

func (s *smtpServer) setAuthError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authError = message
}

func (s *smtpServer) serve(conn net.Conn, encrypted bool) {
	defer func() { conn.Close() }()

	e := email{tls: encrypted}
	r := bufio.NewReader(conn)
	reply := func(line string) { fmt.Fprintf(conn, "%s\r\n", line) }

	reply("220 mail.example.org ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(strings.TrimSpace(line), " ")

		switch strings.ToUpper(verb) {
		case "EHLO":
			reply("250-mail.example.org")
			if !e.tls {
				reply("250-STARTTLS")
			}
			reply("250 AUTH PLAIN")
		case "STARTTLS":
			reply("220 ready")
			conn = tls.Server(conn, s.tlsConfig)
			r = bufio.NewReader(conn)
			e.tls = true
		case "AUTH":
			s.mu.Lock()
			authError := s.authError
			s.mu.Unlock()
			if authError != "" {
				reply("535 " + authError)

				continue
			}
			token, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(arg, "PLAIN "))
			if fields := strings.Split(string(token), "\x00"); len(fields) == 3 {
				e.username, e.password = fields[1], fields[2]
			}
			reply("235 ok")
		case "RCPT":
			if s.reject != "" && strings.Contains(arg, s.reject) {
				reply("550 no such user")

				continue
			}
			e.to = append(e.to, strings.Trim(strings.TrimPrefix(arg, "TO:"), "<>"))
			reply("250 ok")
		case "DATA":
			reply("354 go ahead")
			var data strings.Builder
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if line == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(line, "."))
			}
			if err := e.parse(data.String()); err != nil {
				reply("554 " + err.Error())

				continue
			}
			s.received <- e
			reply("250 ok")
		case "QUIT":
			reply("221 bye")

			return
		default:
			reply("250 ok")
		}
	}
}

func (e *email) parse(data string) error {
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		return err
	}
	if e.subject, err = new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject")); err != nil {
		return err
	}
	if e.contentType, _, err = mime.ParseMediaType(msg.Header.Get("Content-Type")); err != nil {
		return err
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	e.body = strings.ReplaceAll(string(body), "\r\n", "\n")

	return err
}
