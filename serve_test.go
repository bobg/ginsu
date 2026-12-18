package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNewServerSMTPConfig(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		smtpAddr       string
		smtpFrom       string
		wantSMTPHost   string
		wantSMTPFrom   string
		wantFromHeader string
	}{
		{
			name:           "defaults",
			smtpAddr:       "",
			smtpFrom:       "",
			wantSMTPHost:   "localhost:25",
			wantSMTPFrom:   "noreply@localhost",
			wantFromHeader: `"Ginsu" <noreply@localhost>`,
		},
		{
			name:           "host_port_default_from",
			smtpAddr:       "emphatic.com:25",
			smtpFrom:       "",
			wantSMTPHost:   "emphatic.com:25",
			wantSMTPFrom:   "noreply@emphatic.com",
			wantFromHeader: `"Ginsu" <noreply@emphatic.com>`,
		},
		{
			name:           "host_without_port",
			smtpAddr:       "emphatic.com",
			smtpFrom:       "",
			wantSMTPHost:   "emphatic.com:25",
			wantSMTPFrom:   "noreply@emphatic.com",
			wantFromHeader: `"Ginsu" <noreply@emphatic.com>`,
		},
		{
			name:           "custom_from_with_name",
			smtpAddr:       "emphatic.com:25",
			smtpFrom:       "Custom <ginsu@emphatic.com>",
			wantSMTPHost:   "emphatic.com:25",
			wantSMTPFrom:   "ginsu@emphatic.com",
			wantFromHeader: `"Custom" <ginsu@emphatic.com>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newServer(ctx, ":7949", t.TempDir(), tc.smtpAddr, tc.smtpFrom, "")
			if err != nil {
				t.Fatalf("newServer: %v", err)
			}
			if s.smtpHost != tc.wantSMTPHost {
				t.Errorf("smtpHost = %q, want %q", s.smtpHost, tc.wantSMTPHost)
			}
			if s.smtpFrom != tc.wantSMTPFrom {
				t.Errorf("smtpFrom = %q, want %q", s.smtpFrom, tc.wantSMTPFrom)
			}
			if s.fromHeader != tc.wantFromHeader {
				t.Errorf("fromHeader = %q, want %q", s.fromHeader, tc.wantFromHeader)
			}
		})
	}
}

type mockSMTP struct {
	ln       net.Listener
	mu       sync.Mutex
	mailFrom string
	rcptTo   []string
	data     []byte
	wg       sync.WaitGroup
}

func startMockSMTP(t *testing.T) *mockSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	m := &mockSMTP{ln: ln}
	m.wg.Add(1)
	go m.serve(t)
	t.Cleanup(func() {
		_ = ln.Close()
		m.wg.Wait()
	})
	return m
}

func (m *mockSMTP) addr() string {
	return m.ln.Addr().String()
}

func (m *mockSMTP) serve(t *testing.T) {
	defer m.wg.Done()
	for {
		conn, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.handleConn(t, conn)
	}
}

func (m *mockSMTP) handleConn(t *testing.T, conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	writeLine := func(s string) {
		_, _ = fmt.Fprintf(conn, "%s\r\n", s)
	}

	writeLine("220 mock.local ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)

		switch {
		case strings.HasPrefix(upper, "EHLO "), strings.HasPrefix(upper, "HELO "):
			writeLine("250 mock.local")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			m.mu.Lock()
			m.mailFrom = line
			m.mu.Unlock()
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			m.mu.Lock()
			m.rcptTo = append(m.rcptTo, line)
			m.mu.Unlock()
			writeLine("250 OK")
		case upper == "DATA":
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			var buf bytes.Buffer
			for {
				dline, err := r.ReadString('\n')
				if err != nil {
					t.Errorf("reading DATA: %v", err)
					return
				}
				if dline == ".\r\n" || dline == ".\n" {
					break
				}
				buf.WriteString(dline)
			}
			m.mu.Lock()
			m.data = buf.Bytes()
			m.mu.Unlock()
			writeLine("250 OK")
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("502 Unrecognized command")
		}
	}
}

func TestAuth2HandlerSendsMail(t *testing.T) {
	ctx := context.Background()

	t.Run("derived_base_url", func(t *testing.T) {
		m := startMockSMTP(t)
		configdir := t.TempDir()
		const user = "user@gmail.com"
		if err := os.MkdirAll(filepath.Join(configdir, user), 0755); err != nil {
			t.Fatal(err)
		}

		s, err := newServer(ctx, ":7949", configdir, m.addr(), "noreply@emphatic.com", "")
		if err != nil {
			t.Fatalf("newServer: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://emphatic.com:7949/auth2?addr="+user, nil)
		rec := httptest.NewRecorder()
		if err := s.auth2Handler(rec, req); err != nil {
			t.Fatalf("auth2Handler: %v", err)
		}

		m.mu.Lock()
		mailFrom := m.mailFrom
		rcptTo := append([]string(nil), m.rcptTo...)
		data := append([]byte(nil), m.data...)
		m.mu.Unlock()

		if mailFrom != "MAIL FROM:<noreply@emphatic.com>" {
			t.Errorf("MAIL FROM = %q, want %q", mailFrom, "MAIL FROM:<noreply@emphatic.com>")
		}
		if len(rcptTo) != 1 || rcptTo[0] != "RCPT TO:<user@gmail.com>" {
			t.Errorf("RCPT TO = %v, want [RCPT TO:<user@gmail.com>]", rcptTo)
		}
		if !bytes.Contains(data, []byte("\r\n")) {
			t.Errorf("expected CRLF line endings in message:\n%q", string(data))
		}
		if bytes.Contains(bytes.ReplaceAll(data, []byte("\r\n"), nil), []byte("\n")) {
			t.Errorf("found bare LF in message:\n%q", string(data))
		}
		msg := string(data)
		for _, want := range []string{
			"From: \"Ginsu\" <noreply@emphatic.com>\r\n",
			"To: user@gmail.com\r\n",
			"Subject: Ginsu authentication\r\n",
			"http://emphatic.com:7949/auth3?",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("message missing %q;\ngot:\n%s", want, msg)
			}
		}
	})

	t.Run("explicit_base_url", func(t *testing.T) {
		m := startMockSMTP(t)
		configdir := t.TempDir()
		const user = "user@gmail.com"
		if err := os.MkdirAll(filepath.Join(configdir, user), 0755); err != nil {
			t.Fatal(err)
		}

		s, err := newServer(ctx, ":7949", configdir, m.addr(), "noreply@emphatic.com", "https://emphatic.com/ginsu/")
		if err != nil {
			t.Fatalf("newServer: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://localhost:7949/auth2?addr="+user, nil)
		rec := httptest.NewRecorder()
		if err := s.auth2Handler(rec, req); err != nil {
			t.Fatalf("auth2Handler: %v", err)
		}

		m.mu.Lock()
		msg := string(m.data)
		m.mu.Unlock()

		if !strings.Contains(msg, "https://emphatic.com/ginsu/auth3?") {
			t.Errorf("message missing explicit base URL link;\ngot:\n%s", msg)
		}
	})
}
