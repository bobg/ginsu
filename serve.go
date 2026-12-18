package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/bobg/basexx/v2"
	"github.com/bobg/errors"
	"github.com/bobg/mid"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
)

func (maincmd) doServe(ctx context.Context, addr, configdir, smtpAddr, smtpFrom, baseURL string, _ []string) error {
	outerCtx := ctx

	s, err := newServer(ctx, addr, configdir, smtpAddr, smtpFrom, baseURL)
	if err != nil {
		return errors.Wrap(err, "creating server")
	}

	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var listenAndServeErr error
	go func() {
		listenAndServeErr = s.ListenAndServe()
		if errors.Is(listenAndServeErr, http.ErrServerClosed) {
			log.Printf("Server closed")
			listenAndServeErr = nil
		}
	}()

	log.Printf("Listening on %s", addr)

	<-ctx.Done()
	err = s.Shutdown(outerCtx)

	return errors.Join(err, listenAndServeErr)
}

func newServer(ctx context.Context, addr, configdir, smtpAddr, smtpFrom, baseURL string) (*server, error) {
	if smtpAddr == "" {
		smtpAddr = "localhost:25"
	}
	smtpHostName, _, err := net.SplitHostPort(smtpAddr)
	if err != nil {
		smtpAddr = net.JoinHostPort(smtpAddr, "25")
		smtpHostName, _, err = net.SplitHostPort(smtpAddr)
		if err != nil {
			return nil, errors.Wrapf(err, "parsing SMTP address %s", smtpAddr)
		}
	}

	if smtpFrom == "" {
		smtpFrom = fmt.Sprintf("noreply@%s", smtpHostName)
	}
	fromAddr, err := mail.ParseAddress(smtpFrom)
	if err != nil {
		return nil, errors.Wrapf(err, "parsing sender address %s", smtpFrom)
	}
	if fromAddr.Name == "" {
		fromAddr.Name = "Ginsu"
	}

	mux := http.NewServeMux()
	s := &server{
		Server: &http.Server{
			Addr:    addr,
			Handler: mux,
		},
		configdir: configdir,
		info:      make(map[string]*userInfo),
		pending:   make(map[string]pendingOAuth),

		smtpHost:   smtpAddr,
		smtpFrom:   fromAddr.Address,
		fromHeader: fromAddr.String(),
		smtpAuth:   nil,
		baseURL:    strings.TrimRight(baseURL, "/"),
	}

	mux.Handle("POST /add", mid.JSON(s.addHandler))
	mux.Handle("GET /info", mid.JSON(s.infoHandler))
	mux.Handle("/auth", http.HandlerFunc(authHandler))
	mux.Handle("/auth2", mid.Err(s.auth2Handler))
	mux.Handle("/auth3", mid.Err(s.auth3Handler))
	mux.Handle("/auth4", mid.Err(s.auth4Handler))
	mux.Handle("/healthz", mid.Err(s.healthzHandler))

	return s, nil
}

type server struct {
	*http.Server
	configdir  string
	smtpHost   string
	smtpFrom   string
	fromHeader string
	smtpAuth   smtp.Auth
	baseURL    string

	mu      sync.Mutex // protects the following
	info    map[string]*userInfo
	pending map[string]pendingOAuth
}

type pendingOAuth struct {
	addr       string
	verifier   string
	redirect   string
	vtokenFile string
	expiresAt  time.Time
}

func validUserAddr(addr string) bool {
	return addr != "" && addr != "." && addr != ".." && filepath.Base(addr) == addr && !strings.ContainsAny(addr, "/\\")
}

func (s *server) credsFile(user string) string {
	perUser := filepath.Join(s.configdir, user, "creds.json")
	if _, err := os.Stat(perUser); err == nil {
		return perUser
	}
	shared := filepath.Join(s.configdir, "creds.json")
	if _, err := os.Stat(shared); err == nil {
		return shared
	}
	return perUser
}

func (s *server) requestBaseURL(req *http.Request) string {
	if s.baseURL != "" {
		return s.baseURL
	}
	scheme := "http"
	if req.TLS != nil || strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := req.Host
	if host == "" {
		host = s.Addr
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

type userInfo struct {
	latestSuccess time.Time // last successful delivery
	latestFailure time.Time // last failed delivery
	numSuccesses  int
	numFailures   int
}

func (*server) healthzHandler(w http.ResponseWriter, _ *http.Request) error {
	_, err := fmt.Fprintf(w, "ok\n")
	return err
}

type addRequest struct {
	User      string `json:"user"`      // e.g. "ricky.ricardo@gmail.com"
	Message   []byte `json:"message"`   // the raw message content
	Signature []byte `json:"signature"` // the ed25519 signature of the message
	Fast      bool   `json:"fast"`
}

type addResponse struct {
	MessageID string `json:"message_id"`
}

func (s *server) addHandler(ctx context.Context, addReq *addRequest) (_ *addResponse, err error) {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		now := time.Now()

		inf, ok := s.info[addReq.User]
		if !ok {
			inf = &userInfo{}
			s.info[addReq.User] = inf
		}

		if err == nil {
			inf.latestSuccess = now
			inf.numSuccesses++
		} else {
			inf.latestFailure = now
			inf.numFailures++
			log.Printf("Error adding message for user %s: %s", addReq.User, err)
		}
	}()

	keyfile := filepath.Join(s.configdir, addReq.User, "pubkey")
	pubkey, err := os.ReadFile(keyfile)
	if err != nil {
		return nil, errors.Wrapf(err, "reading public key file %s", keyfile)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubkey), addReq.Message, addReq.Signature) {
		return nil, mid.CodeErr{C: http.StatusForbidden}
	}

	var (
		credsfile = s.credsFile(addReq.User)
		tokenfile = filepath.Join(s.configdir, addReq.User, "token.json")
	)

	oauthClient, err := authenticateNonInteractive(ctx, credsfile, tokenfile)
	if err != nil {
		return nil, errors.Wrap(err, "authenticating")
	}

	con, err := newControllerWithClient(ctx, addReq.Fast, rate.Inf, oauthClient, addReq.User)
	if err != nil {
		return nil, errors.Wrap(err, "creating controller")
	}

	msgID, err := con.handleMsgContent(ctx, bytes.NewReader(addReq.Message))
	if err != nil {
		return nil, errors.Wrap(err, "handling message content")
	}

	log.Printf("Added message with ID %s for user %s", msgID, addReq.User)

	resp := &addResponse{
		MessageID: msgID,
	}
	return resp, nil
}

type jinfo struct {
	LatestSuccess string `json:"latest_success,omitempty"`
	LatestFailure string `json:"latest_failure,omitempty"`
	NumSuccesses  int    `json:"num_successes"`
	NumFailures   int    `json:"num_failures"`
}

func (s *server) infoHandler() map[string]jinfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		now    = time.Now()
		jinfos = make(map[string]jinfo, len(s.info))
	)
	for user, inf := range s.info {
		j := jinfo{
			NumSuccesses: inf.numSuccesses,
			NumFailures:  inf.numFailures,
		}
		if !inf.latestSuccess.IsZero() {
			j.LatestSuccess = now.Sub(inf.latestSuccess).Round(time.Second).String() + " ago"
		}
		if !inf.latestFailure.IsZero() {
			j.LatestFailure = now.Sub(inf.latestFailure).Round(time.Second).String() + " ago"
		}
		jinfos[user] = j
	}
	return jinfos
}

func authHandler(w http.ResponseWriter, req *http.Request) {
	http.ServeFileFS(w, req, templates, "templates/auth.html")
}

func (s *server) auth2Handler(w http.ResponseWriter, req *http.Request) error {
	addr := req.FormValue("addr")
	addr = strings.TrimSpace(addr)
	addr = strings.ToLower(addr)
	if !validUserAddr(addr) {
		return mid.CodeErr{C: http.StatusBadRequest}
	}

	http.ServeFileFS(w, req, templates, "templates/auth2.html")

	userDir := filepath.Join(s.configdir, addr)
	_, err := os.Stat(userDir)
	if errors.Is(err, os.ErrNotExist) {
		log.Printf("Config directory for user %s does not exist", addr)
		return nil
	}

	var (
		now        = time.Now()
		vtokenFile = filepath.Join(userDir, "vtoken.json")
	)

	info, err := os.Stat(vtokenFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// ok
	case err != nil:
		log.Printf("Error statting vtoken file %s: %s", vtokenFile, err)
		return nil
	case time.Since(info.ModTime()) < authHysteresis:
		log.Printf("File %s exists and is recent, not re-issuing", vtokenFile)
		return nil
	}

	var (
		exp     = now.Add(expDur)
		expSecs = exp.Unix()
		nonce   [nonceBytes]byte
		secret  [secretBytes]byte
	)

	if _, err := rand.Read(secret[:]); err != nil {
		return errors.Wrap(err, "generating secret")
	}
	if _, err := rand.Read(nonce[:]); err != nil {
		return errors.Wrap(err, "generating nonce")
	}
	vt := vtoken{
		ExpSecs: expSecs,
		Nonce:   nonce[:],
		Secret:  secret[:],
	}
	j, err := json.Marshal(vt)
	if err != nil {
		log.Printf("Error marshaling vtoken: %s", err)
		return nil
	}
	if err := os.WriteFile(vtokenFile, j, 0644); err != nil {
		log.Printf("Error writing vtoken file %s: %s", vtokenFile, err)
		return nil
	}

	h := hmac.New(sha256.New, secret[:])
	if err := binary.Write(h, binary.LittleEndian, expSecs); err != nil {
		log.Printf("Error hashing expiration time: %s", err)
		return nil
	}
	if _, err := h.Write(nonce[:]); err != nil {
		log.Printf("Error hashing nonce: %s", err)
		return nil
	}
	token := h.Sum(nil)

	tokenStr, err := basexx.Convert(string(token[:]), basexx.Binary, basexx.Base50)
	if err != nil {
		log.Printf("Error converting token to Base50: %s", err)
		return nil
	}

	nonceStr, err := basexx.Convert(string(nonce[:]), basexx.Binary, basexx.Base50)
	if err != nil {
		log.Printf("Error converting nonce to Base50: %s", err)
		return nil
	}

	v := url.Values{
		"addr":  []string{addr},
		"exp":   []string{fmt.Sprintf("%d", expSecs)},
		"nonce": []string{nonceStr},
		"token": []string{tokenStr},
	}

	baseURL := s.requestBaseURL(req)

	type tmplData struct {
		From, Addr, Link string
	}
	data := tmplData{
		From: s.fromHeader,
		Addr: addr,
		Link: fmt.Sprintf("%s/auth3?%s", baseURL, v.Encode()),
	}

	log.Printf("Sending link message with addr %s, link %s", data.Addr, data.Link)

	var buf bytes.Buffer
	if err := authMailTmpl.Execute(&buf, data); err != nil {
		log.Printf("Error executing auth mail template: %s", err)
		return nil
	}
	authMail := bytes.ReplaceAll(buf.Bytes(), []byte("\r\n"), []byte("\n"))
	authMail = bytes.ReplaceAll(authMail, []byte("\n"), []byte("\r\n"))

	if err := smtp.SendMail(s.smtpHost, s.smtpAuth, s.smtpFrom, []string{addr}, authMail); err != nil {
		log.Printf("Error sending auth mail to %s: %s", addr, err)
		return nil
	}

	return nil
}

var authMailTmpl = template.Must(template.ParseFS(templates, "templates/authmail.tmpl"))

const (
	secretBytes    = 32
	nonceBytes     = 15 // to make base64 encoding come out nicely
	expDur         = time.Hour
	authHysteresis = 5 * time.Minute  // how long to wait before re-issuing a vtoken
	oauthStateTTL  = 10 * time.Minute // how long a pending OAuth state stays valid
)

// TODO: we only need to store the secret
type vtoken struct {
	ExpSecs int64  `json:"exp_secs"` // expiration time in Unix seconds
	Nonce   []byte `json:"nonce"`    // random nonce
	Secret  []byte `json:"secret"`   // random secret
}

func (s *server) auth3Handler(w http.ResponseWriter, req *http.Request) error {
	var (
		addr       = req.FormValue("addr")
		expSecsStr = req.FormValue("exp")
		nonceStr   = req.FormValue("nonce")
		tokenStr   = req.FormValue("token")
	)

	addr = strings.ToLower(strings.TrimSpace(addr))
	if !validUserAddr(addr) {
		return mid.CodeErr{C: http.StatusBadRequest}
	}

	expSecs, err := strconv.ParseInt(expSecsStr, 10, 64)
	if err != nil {
		return mid.CodeErr{C: http.StatusBadRequest, Err: errors.Wrap(err, "parsing expiration time")}
	}
	exp := time.Unix(expSecs, 0)
	if time.Now().After(exp) {
		return mid.CodeErr{C: http.StatusBadRequest, Err: errors.New("token has expired")}
	}

	nonce, err := basexx.Convert(nonceStr, basexx.Base50, basexx.Binary)
	if err != nil {
		err = errors.Wrap(err, "converting nonce from Base50")
		return mid.CodeErr{C: http.StatusBadRequest, Err: err}
	}

	token, err := basexx.Convert(tokenStr, basexx.Base50, basexx.Binary)
	if err != nil {
		err = errors.Wrap(err, "converting token from Base50")
		return mid.CodeErr{C: http.StatusBadRequest, Err: err}
	}

	var (
		userDir    = filepath.Join(s.configdir, addr)
		vtokenFile = filepath.Join(userDir, "vtoken.json")
	)
	vtokenBytes, err := os.ReadFile(vtokenFile)
	if errors.Is(err, os.ErrNotExist) {
		return mid.CodeErr{C: http.StatusForbidden}
	}
	if err != nil {
		return errors.Wrapf(err, "reading vtoken file %s", vtokenFile)
	}
	var vt vtoken
	if err := json.Unmarshal(vtokenBytes, &vt); err != nil {
		return errors.Wrapf(err, "unmarshalling vtoken from %s", vtokenFile)
	}

	h := hmac.New(sha256.New, vt.Secret)
	if err := binary.Write(h, binary.LittleEndian, expSecs); err != nil {
		return errors.Wrap(err, "hashing expiration time")
	}

	if _, err := h.Write([]byte(nonce)); err != nil {
		return errors.Wrap(err, "hashing nonce")
	}

	var (
		got  = h.Sum(nil)
		want = []byte(token)
	)

	if !hmac.Equal(got, want) {
		return mid.CodeErr{C: http.StatusForbidden, Err: errors.New("invalid token")}
	}

	var (
		credsfile = s.credsFile(addr)
		tokenfile = filepath.Join(s.configdir, addr, "token.json")
		ctx       = req.Context()
	)

	credsBytes, err := os.ReadFile(credsfile)
	if err != nil {
		return errors.Wrapf(err, "reading credentials file %s", credsfile)
	}

	if s.baseURL == "" && !isWebCreds(credsBytes) {
		if _, err := authenticate(ctx, credsfile, tokenfile); err != nil {
			return errors.Wrap(err, "authenticating")
		}
		if err := os.Remove(vtokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("Error removing vtoken file %s: %s", vtokenFile, err)
		}
		http.ServeFileFS(w, req, templates, "templates/auth3.html")
		return nil
	}

	conf, err := oauthConfigFromBytes(credsBytes)
	if err != nil {
		return errors.Wrap(err, "parsing credentials")
	}
	conf.RedirectURL = s.requestBaseURL(req) + "/auth4"

	var stateBytes [32]byte
	if _, err := rand.Read(stateBytes[:]); err != nil {
		return errors.Wrap(err, "generating OAuth state")
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes[:])
	verifier := oauth2.GenerateVerifier()

	now := time.Now()
	s.mu.Lock()
	for k, p := range s.pending {
		if now.After(p.expiresAt) {
			delete(s.pending, k)
		}
	}
	s.pending[state] = pendingOAuth{
		addr:       addr,
		verifier:   verifier,
		redirect:   conf.RedirectURL,
		vtokenFile: vtokenFile,
		expiresAt:  now.Add(oauthStateTTL),
	}
	s.mu.Unlock()

	authURL := conf.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.ApprovalForce,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("login_hint", addr),
	)
	http.Redirect(w, req, authURL, http.StatusFound)
	return nil
}

func (s *server) auth4Handler(w http.ResponseWriter, req *http.Request) error {
	state := req.FormValue("state")
	if errParam := req.FormValue("error"); errParam != "" {
		if state != "" {
			s.mu.Lock()
			delete(s.pending, state)
			s.mu.Unlock()
		}
		return mid.CodeErr{C: http.StatusForbidden, Err: fmt.Errorf("OAuth error: %s", errParam)}
	}

	code := req.FormValue("code")
	if state == "" || code == "" {
		return mid.CodeErr{C: http.StatusBadRequest, Err: errors.New("missing state or code")}
	}

	s.mu.Lock()
	pending, ok := s.pending[state]
	delete(s.pending, state)
	s.mu.Unlock()

	if !ok || time.Now().After(pending.expiresAt) {
		return mid.CodeErr{C: http.StatusForbidden, Err: errors.New("invalid or expired OAuth state")}
	}

	conf, err := oauthConfigFromFile(s.credsFile(pending.addr))
	if err != nil {
		return errors.Wrap(err, "loading credentials")
	}
	conf.RedirectURL = pending.redirect

	tok, err := conf.Exchange(req.Context(), code, oauth2.VerifierOption(pending.verifier))
	if err != nil {
		return errors.Wrap(err, "exchanging authorization code")
	}

	tokenfile := filepath.Join(s.configdir, pending.addr, "token.json")
	if err := writeTokenFile(tokenfile, tok); err != nil {
		return errors.Wrap(err, "writing token file")
	}
	if err := os.Remove(pending.vtokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Error removing vtoken file %s: %s", pending.vtokenFile, err)
	}

	http.ServeFileFS(w, req, templates, "templates/auth3.html")
	return nil
}

//go:embed templates
var templates embed.FS
