package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bobg/mid"
	"golang.org/x/oauth2"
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

func writeTestCreds(t *testing.T, path, kind, tokenURI, redirectURI string) {
	t.Helper()
	payload := map[string]any{
		kind: map[string]any{
			"client_id":     "test-client-id",
			"client_secret": "test-client-secret",
			"auth_uri":      "https://accounts.google.com/o/oauth2/auth",
			"token_uri":     tokenURI,
			"redirect_uris": []string{redirectURI},
		},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWebOAuthFlow(t *testing.T) {
	ctx := context.Background()
	const (
		user        = "user@gmail.com"
		baseURL     = "https://emphatic.com/ginsu"
		redirectURI = baseURL + "/auth4"
	)

	var tokenCalls int
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls++
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if got := r.FormValue("grant_type"); got != "authorization_code" {
			t.Errorf("grant_type = %q, want authorization_code", got)
		}
		if got := r.FormValue("code"); got != "test-code" {
			t.Errorf("code = %q, want test-code", got)
		}
		if got := r.FormValue("redirect_uri"); got != redirectURI {
			t.Errorf("redirect_uri = %q, want %q", got, redirectURI)
		}
		if got := r.FormValue("code_verifier"); got == "" {
			t.Errorf("expected non-empty code_verifier")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-123",
			"refresh_token": "refresh-456",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	m := startMockSMTP(t)
	configdir := t.TempDir()
	userDir := filepath.Join(configdir, user)
	if err := os.MkdirAll(userDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestCreds(t, filepath.Join(configdir, "creds.json"), "web", tokenSrv.URL, redirectURI)

	s, err := newServer(ctx, ":7949", configdir, m.addr(), "noreply@emphatic.com", baseURL)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}

	req2 := httptest.NewRequest(http.MethodPost, baseURL+"/auth2?addr="+user, nil)
	rec2 := httptest.NewRecorder()
	if err := s.auth2Handler(rec2, req2); err != nil {
		t.Fatalf("auth2Handler: %v", err)
	}

	m.mu.Lock()
	msg := string(m.data)
	m.mu.Unlock()

	idx := strings.Index(msg, baseURL+"/auth3?")
	if idx < 0 {
		t.Fatalf("auth mail missing /auth3 link:\n%s", msg)
	}
	link := strings.TrimSpace(msg[idx:])
	parsedLink, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parsing auth3 link %q: %v", link, err)
	}

	req3 := httptest.NewRequest(http.MethodGet, "/auth3?"+parsedLink.RawQuery, nil)
	rec3 := httptest.NewRecorder()
	if err := s.auth3Handler(rec3, req3); err != nil {
		t.Fatalf("auth3Handler: %v", err)
	}
	if rec3.Code != http.StatusFound {
		t.Fatalf("auth3 status = %d, want %d", rec3.Code, http.StatusFound)
	}

	loc, err := url.Parse(rec3.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parsing redirect Location: %v", err)
	}
	q := loc.Query()
	for k, want := range map[string]string{
		"access_type":           "offline",
		"prompt":                "consent",
		"code_challenge_method": "S256",
		"login_hint":            user,
		"redirect_uri":          redirectURI,
	} {
		if got := q.Get(k); got != want {
			t.Errorf("redirect query %s = %q, want %q", k, got, want)
		}
	}
	state := q.Get("state")
	if state == "" {
		t.Fatal("redirect missing state")
	}

	req4 := httptest.NewRequest(http.MethodGet, "/auth4?state="+url.QueryEscape(state)+"&code=test-code", nil)
	rec4 := httptest.NewRecorder()
	if err := s.auth4Handler(rec4, req4); err != nil {
		t.Fatalf("auth4Handler: %v", err)
	}
	if rec4.Code != http.StatusOK {
		t.Fatalf("auth4 status = %d, want %d", rec4.Code, http.StatusOK)
	}
	if !strings.Contains(rec4.Body.String(), "Authentication complete") {
		t.Errorf("auth4 body missing completion message: %s", rec4.Body.String())
	}
	if tokenCalls != 1 {
		t.Errorf("token endpoint calls = %d, want 1", tokenCalls)
	}

	tokenfile := filepath.Join(userDir, "token.json")
	info, err := os.Stat(tokenfile)
	if err != nil {
		t.Fatalf("stat token.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("token.json mode = %o, want 0600", perm)
	}
	tokBytes, err := os.ReadFile(tokenfile)
	if err != nil {
		t.Fatal(err)
	}
	var tok oauth2.Token
	if err := json.Unmarshal(tokBytes, &tok); err != nil {
		t.Fatalf("unmarshal token.json: %v", err)
	}
	if tok.AccessToken != "access-123" || tok.RefreshToken != "refresh-456" {
		t.Errorf("got token %+v, want access-123 / refresh-456", tok)
	}

	if _, err := os.Stat(filepath.Join(userDir, "vtoken.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected vtoken.json to be removed, stat err = %v", err)
	}

	// Replaying the same state must be rejected with 403.
	replayReq := httptest.NewRequest(http.MethodGet, "/auth4?state="+url.QueryEscape(state)+"&code=test-code", nil)
	replayRec := httptest.NewRecorder()
	replayErr := s.auth4Handler(replayRec, replayReq)
	var codeErr mid.CodeErr
	if !errors.As(replayErr, &codeErr) || codeErr.C != http.StatusForbidden {
		t.Errorf("replay err = %v, want CodeErr(403)", replayErr)
	}
}

func TestAuth4Errors(t *testing.T) {
	s, err := newServer(context.Background(), ":7949", t.TempDir(), "localhost:25", "noreply@emphatic.com", "https://emphatic.com/ginsu")
	if err != nil {
		t.Fatal(err)
	}

	s.mu.Lock()
	s.pending["err-state"] = pendingOAuth{
		addr:      "user@gmail.com",
		expiresAt: time.Now().Add(time.Minute),
	}
	s.mu.Unlock()

	errReq := httptest.NewRequest(http.MethodGet, "/auth4?error=access_denied&state=err-state", nil)
	var codeErr mid.CodeErr
	if err := s.auth4Handler(httptest.NewRecorder(), errReq); !errors.As(err, &codeErr) || codeErr.C != http.StatusForbidden {
		t.Errorf("error param err = %v, want CodeErr(403)", err)
	}
	s.mu.Lock()
	_, stillPresent := s.pending["err-state"]
	s.mu.Unlock()
	if stillPresent {
		t.Error("expected err-state to be deleted from pending map")
	}

	for _, raw := range []string{"/auth4?state=only", "/auth4?code=only", "/auth4"} {
		req := httptest.NewRequest(http.MethodGet, raw, nil)
		if err := s.auth4Handler(httptest.NewRecorder(), req); !errors.As(err, &codeErr) || codeErr.C != http.StatusBadRequest {
			t.Errorf("%s err = %v, want CodeErr(400)", raw, err)
		}
	}

	unkReq := httptest.NewRequest(http.MethodGet, "/auth4?state=unknown&code=abc", nil)
	if err := s.auth4Handler(httptest.NewRecorder(), unkReq); !errors.As(err, &codeErr) || codeErr.C != http.StatusForbidden {
		t.Errorf("unknown state err = %v, want CodeErr(403)", err)
	}
}

func TestAuthenticateNonInteractive(t *testing.T) {
	ctx := context.Background()

	var refreshCalls int
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "refreshed-access",
			"refresh_token": "refresh-xyz",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	dir := t.TempDir()
	credsfile := filepath.Join(dir, "creds.json")
	writeTestCreds(t, credsfile, "web", tokenSrv.URL, "https://emphatic.com/ginsu/auth4")

	// Missing token.json returns an error immediately.
	missingToken := filepath.Join(dir, "missing.json")
	if _, err := authenticateNonInteractive(ctx, credsfile, missingToken); err == nil {
		t.Fatal("expected error for missing token.json")
	}

	// Valid cached token does not hit the token endpoint.
	validToken := filepath.Join(dir, "valid.json")
	if err := writeTokenFile(validToken, &oauth2.Token{
		AccessToken:  "valid-access",
		RefreshToken: "refresh-xyz",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticateNonInteractive(ctx, credsfile, validToken); err != nil {
		t.Fatalf("valid token authenticateNonInteractive: %v", err)
	}
	if refreshCalls != 0 {
		t.Errorf("refreshCalls = %d, want 0 for valid cached token", refreshCalls)
	}

	// Expired token refreshes and persists updated token with mode 0600.
	expiredToken := filepath.Join(dir, "expired.json")
	if err := writeTokenFile(expiredToken, &oauth2.Token{
		AccessToken:  "old-access",
		RefreshToken: "refresh-xyz",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticateNonInteractive(ctx, credsfile, expiredToken); err != nil {
		t.Fatalf("expired token authenticateNonInteractive: %v", err)
	}
	if refreshCalls != 1 {
		t.Errorf("refreshCalls = %d, want 1", refreshCalls)
	}
	info, err := os.Stat(expiredToken)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("refreshed token.json mode = %o, want 0600", perm)
	}
	b, err := os.ReadFile(expiredToken)
	if err != nil {
		t.Fatal(err)
	}
	var gotTok oauth2.Token
	if err := json.Unmarshal(b, &gotTok); err != nil {
		t.Fatal(err)
	}
	if gotTok.AccessToken != "refreshed-access" {
		t.Errorf("AccessToken = %q, want refreshed-access", gotTok.AccessToken)
	}
}

func TestCredsFileAndIsWebCreds(t *testing.T) {
	dir := t.TempDir()
	user := "user@gmail.com"
	userDir := filepath.Join(dir, user)
	if err := os.MkdirAll(userDir, 0755); err != nil {
		t.Fatal(err)
	}

	s, err := newServer(context.Background(), ":7949", dir, "localhost:25", "noreply@emphatic.com", "")
	if err != nil {
		t.Fatal(err)
	}

	perUser := filepath.Join(userDir, "creds.json")
	shared := filepath.Join(dir, "creds.json")

	// Neither exists -> defaults to per-user path.
	if got := s.credsFile(user); got != perUser {
		t.Errorf("credsFile (none) = %q, want %q", got, perUser)
	}

	// Only shared exists -> returns shared.
	writeTestCreds(t, shared, "web", "https://example.com/tok", "https://emphatic.com/ginsu/auth4")
	if got := s.credsFile(user); got != shared {
		t.Errorf("credsFile (shared) = %q, want %q", got, shared)
	}

	// Both exist -> per-user takes precedence.
	writeTestCreds(t, perUser, "installed", "https://example.com/tok", "http://localhost")
	if got := s.credsFile(user); got != perUser {
		t.Errorf("credsFile (per-user) = %q, want %q", got, perUser)
	}

	webBytes, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	installedBytes, err := os.ReadFile(perUser)
	if err != nil {
		t.Fatal(err)
	}
	if !isWebCreds(webBytes) {
		t.Error("expected isWebCreds to return true for web creds")
	}
	if isWebCreds(installedBytes) {
		t.Error("expected isWebCreds to return false for installed creds")
	}
	if isWebCreds([]byte(`{"web": null}`)) {
		t.Error("expected isWebCreds to return false for null web field")
	}
}
