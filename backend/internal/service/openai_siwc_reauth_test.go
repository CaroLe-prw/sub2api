package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type siwcReauthEncryptor struct{}

func (siwcReauthEncryptor) Encrypt(plaintext string) (string, error) {
	return "ENC:" + plaintext, nil
}

func (siwcReauthEncryptor) Decrypt(ciphertext string) (string, error) {
	if !strings.HasPrefix(ciphertext, "ENC:") {
		return "", errors.New("not encrypted")
	}
	return strings.TrimPrefix(ciphertext, "ENC:"), nil
}

type siwcReauthAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *siwcReauthAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

type siwcReauthRepo struct {
	host        string
	ciphertext  string
	resetCalls  int
	savedFrom   string
	savedResult string
}

func (r *siwcReauthRepo) SIWCRegistration(_ context.Context, _ int64, host string) (string, string, error) {
	if r.host == "" {
		r.host = host
	}
	return r.host, r.ciphertext, nil
}

func (r *siwcReauthRepo) ResetSIWCRegistration(_ context.Context, _ int64, expected, host string) (string, error) {
	if expected != r.ciphertext {
		return "", context.Canceled
	}
	r.resetCalls++
	r.host = host
	return host, nil
}

func (r *siwcReauthRepo) GetSIWCCredentials(context.Context, int64) (string, error) {
	return r.ciphertext, nil
}

func (r *siwcReauthRepo) SaveSIWCCredentials(_ context.Context, _ int64, _ map[string]any, expected, replacement string, _ bool) (bool, error) {
	if expected != r.ciphertext {
		return false, nil
	}
	r.savedFrom = expected
	r.savedResult = replacement
	r.ciphertext = replacement
	return true, nil
}

func (r *siwcReauthRepo) PauseSIWCGrant(context.Context, *Account, string, bool, time.Time, string) (bool, error) {
	return false, nil
}

func (r *siwcReauthRepo) ListSIWCAccountIDs(context.Context) ([]int64, error) {
	if r.ciphertext == "" {
		return nil, nil
	}
	return []int64{7}, nil
}

type siwcReauthTokenClient struct {
	OpenAIOAuthClient
	subject string
	email   string
}

func (c *siwcReauthTokenClient) SIWCToken(context.Context, url.Values, string, string) (*openai.TokenResponse, *openai.SIWCIdentity, error) {
	return &openai.TokenResponse{AccessToken: "at", RefreshToken: "rt", IDToken: "id", ExpiresIn: 3600, Scope: openai.SIWCScopes},
		&openai.SIWCIdentity{RegisteredClaims: jwt.RegisteredClaims{Subject: c.subject}, Email: c.email}, nil
}

func newSIWCReauthService(repo *siwcReauthRepo, client *siwcReauthTokenClient) *OpenAISIWCService {
	account := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"email": "user@example.com"}, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
	cfg := &config.Config{}
	cfg.Totp.EncryptionKeyConfigured = true
	return NewOpenAISIWCService(repo, &siwcReauthAccountRepo{account: account}, nil, client, siwcReauthEncryptor{}, cfg)
}

func encryptedSIWCGrant(t *testing.T, grant siwcGrant) string {
	raw, err := json.Marshal(grant)
	require.NoError(t, err)
	return "ENC:" + string(raw)
}

func TestSIWCBeginReregistersWhenSavedGrantIsUnreadable(t *testing.T) {
	repo := &siwcReauthRepo{host: "urn:uuid:old", ciphertext: "garbage-from-lost-key"}
	svc := newSIWCReauthService(repo, &siwcReauthTokenClient{})

	result, err := svc.BeginSIWCAuthorization(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, 1, repo.resetCalls)
	require.NotEqual(t, "urn:uuid:old", repo.host)

	u, err := url.Parse(result.AuthURL)
	require.NoError(t, err)
	require.Equal(t, openai.SIWCDynamicClientID, u.Query().Get("client_id"))
	require.Equal(t, repo.host, u.Query().Get("ext_agent_host_id"))
	require.Empty(t, u.Query().Get("id_token_hint"))
}

func TestSIWCBeginReusesReadableRegistration(t *testing.T) {
	repo := &siwcReauthRepo{host: "urn:uuid:old"}
	repo.ciphertext = encryptedSIWCGrant(t, siwcGrant{ClientID: "issued-client", Subject: "sub", IDToken: "hint"})
	svc := newSIWCReauthService(repo, &siwcReauthTokenClient{})

	result, err := svc.BeginSIWCAuthorization(context.Background(), 7)
	require.NoError(t, err)
	require.Zero(t, repo.resetCalls)

	u, err := url.Parse(result.AuthURL)
	require.NoError(t, err)
	require.Equal(t, "issued-client", u.Query().Get("client_id"))
	require.Equal(t, "urn:uuid:old", u.Query().Get("ext_agent_host_id"))
}

func TestSIWCStatusReportsUnreadableGrantAsNeedsReauth(t *testing.T) {
	repo := &siwcReauthRepo{host: "urn:uuid:old", ciphertext: "garbage-from-lost-key"}
	svc := newSIWCReauthService(repo, &siwcReauthTokenClient{})

	status, err := svc.SIWCStatus(context.Background(), 7)
	require.NoError(t, err)
	require.False(t, status.Bound)
	require.True(t, status.NeedsReauth)
}

func TestSIWCCompleteOverwritesUnreadableGrant(t *testing.T) {
	repo := &siwcReauthRepo{host: "urn:uuid:old", ciphertext: "garbage-from-lost-key"}
	svc := newSIWCReauthService(repo, &siwcReauthTokenClient{subject: "new-subject", email: "user@example.com"})

	result, err := svc.BeginSIWCAuthorization(context.Background(), 7)
	require.NoError(t, err)
	authURL, err := url.Parse(result.AuthURL)
	require.NoError(t, err)

	callback := "http://127.0.0.1:1455/auth/callback?" + url.Values{
		"state":     {authURL.Query().Get("state")},
		"code":      {"code"},
		"client_id": {"issued-client"},
	}.Encode()
	require.NoError(t, svc.CompleteSIWCAuthorization(context.Background(), 7, result.SessionID, callback))
	require.Equal(t, "garbage-from-lost-key", repo.savedFrom)

	grant, ok := svc.decodeSIWCGrant(repo.savedResult)
	require.True(t, ok)
	require.Equal(t, "issued-client", grant.ClientID)
	require.Equal(t, "new-subject", grant.Subject)
	require.Equal(t, repo.host, grant.HostID)
}

func TestSIWCCompleteStillRejectsChangedSubscriberForReadableGrant(t *testing.T) {
	repo := &siwcReauthRepo{host: "urn:uuid:old"}
	repo.ciphertext = encryptedSIWCGrant(t, siwcGrant{ClientID: "issued-client", Subject: "old-subject"})
	svc := newSIWCReauthService(repo, &siwcReauthTokenClient{subject: "other-subject", email: "user@example.com"})

	result, err := svc.BeginSIWCAuthorization(context.Background(), 7)
	require.NoError(t, err)
	authURL, err := url.Parse(result.AuthURL)
	require.NoError(t, err)

	callback := "http://127.0.0.1:1455/auth/callback?" + url.Values{
		"state": {authURL.Query().Get("state")},
		"code":  {"code"},
	}.Encode()
	require.ErrorContains(t, svc.CompleteSIWCAuthorization(context.Background(), 7, result.SessionID, callback), "subscriber changed")
	require.Empty(t, repo.savedResult)
}
