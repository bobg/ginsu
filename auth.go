package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/bobg/errors"
	"github.com/bobg/oauther/v5"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
)

func (maincmd) doAuth(ctx context.Context, credsfile, tokenfile string, _ []string) error {
	_, err := authenticate(ctx, credsfile, tokenfile)
	return err
}

func authenticate(ctx context.Context, credsfile, tokenfile string) (*http.Client, error) {
	creds, err := os.ReadFile(credsfile)
	if err != nil {
		return nil, errors.Wrapf(err, "reading credentials file %s", credsfile)
	}
	return oauther.Client(ctx, tokenfile, creds, gmail.GmailInsertScope)
}

func isWebCreds(creds []byte) bool {
	var j struct {
		Web json.RawMessage `json:"web"`
	}
	if err := json.Unmarshal(creds, &j); err != nil {
		return false
	}
	return len(j.Web) > 0 && string(j.Web) != "null"
}

func oauthConfigFromBytes(creds []byte) (*oauth2.Config, error) {
	return google.ConfigFromJSON(creds, gmail.GmailInsertScope)
}

func oauthConfigFromFile(credsfile string) (*oauth2.Config, error) {
	creds, err := os.ReadFile(credsfile)
	if err != nil {
		return nil, errors.Wrapf(err, "reading credentials file %s", credsfile)
	}
	return oauthConfigFromBytes(creds)
}

func writeTokenFile(tokenfile string, tok *oauth2.Token) error {
	dir := filepath.Dir(tokenfile)
	tmp, err := os.CreateTemp(dir, ".token-*.tmp")
	if err != nil {
		return errors.Wrapf(err, "creating temp token file in %s", dir)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return errors.Wrapf(err, "chmod temp token file %s", tmpName)
	}

	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(tok); err != nil {
		_ = tmp.Close()
		return errors.Wrap(err, "encoding token")
	}
	if err := tmp.Close(); err != nil {
		return errors.Wrapf(err, "closing temp token file %s", tmpName)
	}
	if err := os.Rename(tmpName, tokenfile); err != nil {
		return errors.Wrapf(err, "renaming temp token file to %s", tokenfile)
	}
	cleanup = false
	return nil
}

func authenticateNonInteractive(ctx context.Context, credsfile, tokenfile string) (*http.Client, error) {
	conf, err := oauthConfigFromFile(credsfile)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(tokenfile)
	if err != nil {
		return nil, errors.Wrapf(err, "opening token file %s", tokenfile)
	}
	defer f.Close()

	tok := new(oauth2.Token)
	if err := json.NewDecoder(f).Decode(tok); err != nil {
		return nil, errors.Wrapf(err, "decoding token file %s", tokenfile)
	}

	if !tok.Valid() {
		newTok, err := conf.TokenSource(ctx, tok).Token()
		if err != nil {
			return nil, errors.Wrap(err, "refreshing token")
		}
		if err := writeTokenFile(tokenfile, newTok); err != nil {
			return nil, err
		}
		tok = newTok
	}

	return conf.Client(ctx, tok), nil
}
