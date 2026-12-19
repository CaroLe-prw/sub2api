package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/google/uuid"
)

const OpenAISIWCEnabledKey = "openai_siwc"

const maxOpenAISIWCCallbackURL = 8192

type OpenAISIWCRepository interface {
	SIWCRegistration(ctx context.Context, accountID int64, hostID string) (string, string, error)
	ResetSIWCRegistration(ctx context.Context, accountID int64, expected, hostID string) (string, error)
	GetSIWCCredentials(ctx context.Context, accountID int64) (string, error)
	SaveSIWCCredentials(ctx context.Context, accountID int64, credentials map[string]any, expected, replacement string, exactCredentials bool) (bool, error)
	PauseSIWCGrant(ctx context.Context, account *Account, expected string, permanent bool, until time.Time, reason string) (bool, error)
	ListSIWCAccountIDs(ctx context.Context) ([]int64, error)
}

type openAISIWCTokenClient interface {
	SIWCToken(ctx context.Context, form url.Values, proxyURL, nonce string) (*openai.TokenResponse, *openai.SIWCIdentity, error)
}

var errSIWCGrantUnreadable = infraerrors.Conflict("OPENAI_SIWC_GRANT_UNREADABLE", "Saved ChatGPT Plan credentials cannot be read; authorize this account again")

func (s *OpenAISIWCService) decodeSIWCGrant(ciphertext string) (*siwcGrant, bool) {
	plain, err := s.encryptor.Decrypt(ciphertext)
	if err != nil {
		return nil, false
	}
	var grant siwcGrant
	if json.Unmarshal([]byte(plain), &grant) != nil || grant.ClientID == "" || grant.Subject == "" {
		return nil, false
	}
	return &grant, true
}

type siwcGrant struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ClientID     string `json:"client_id"`
	HostID       string `json:"host_id"`
	Subject      string `json:"subject"`
	Email        string `json:"email"`
	Workspace    string `json:"workspace"`
	Scope        string `json:"scope"`
	ExpiresAt    int64  `json:"expires_at"`
}

type OpenAISIWCStatus struct {
	Bound       bool  `json:"bound"`
	Enabled     bool  `json:"enabled"`
	ExpiresAt   int64 `json:"expires_at,omitempty"`
	NeedsReauth bool  `json:"needs_reauth,omitempty"`
}

type OpenAISIWCService struct {
	repo        OpenAISIWCRepository
	accountRepo AccountRepository
	proxyRepo   ProxyRepository
	oauthClient OpenAIOAuthClient
	encryptor   SecretEncryptor
	sessions    *openai.SessionStore
	durableKey  bool
}

func NewOpenAISIWCService(
	repo OpenAISIWCRepository,
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	oauthClient OpenAIOAuthClient,
	encryptor SecretEncryptor,
	cfg *config.Config,
) *OpenAISIWCService {
	return &OpenAISIWCService{
		repo:        repo,
		accountRepo: accountRepo,
		proxyRepo:   proxyRepo,
		oauthClient: oauthClient,
		encryptor:   encryptor,
		sessions:    openai.NewSessionStore(),
		durableKey:  cfg != nil && cfg.Totp.EncryptionKeyConfigured,
	}
}

func (a *Account) IsSIWCEnabled() bool {
	return a != nil && a.Platform == PlatformOpenAI && a.Type == AccountTypeOAuth && !a.IsShadow() && !a.IsOpenAIPersonalAccessToken() && !a.IsOpenAIAgentIdentity() && a.Extra[OpenAISIWCEnabledKey] == true
}

func (s *OpenAISIWCService) ready() error {
	if s == nil || s.repo == nil || s.accountRepo == nil {
		return infraerrors.ServiceUnavailable("OPENAI_SIWC_UNAVAILABLE", "SIWC credential storage is unavailable")
	}
	if s.encryptor == nil {
		return infraerrors.ServiceUnavailable("OPENAI_SIWC_ENCRYPTION_UNAVAILABLE", "SIWC credential encryption is unavailable")
	}
	if !s.durableKey {
		return infraerrors.ServiceUnavailable("OPENAI_SIWC_ENCRYPTION_KEY_REQUIRED", "Configure totp.encryption_key (or TOTP_ENCRYPTION_KEY) before using ChatGPT Plan; an auto-generated key changes on every restart")
	}
	return nil
}

func (s *OpenAISIWCService) accountFor(ctx context.Context, id int64) (*Account, error) {
	account, err := s.accountRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, infraerrors.NotFound("ACCOUNT_NOT_FOUND", "account not found")
	}
	if account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth || account.IsShadow() || account.IsOpenAIPersonalAccessToken() || account.IsOpenAIAgentIdentity() {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_ACCOUNT_UNSUPPORTED", "ChatGPT Plan requires an OpenAI OAuth account")
	}
	return account, nil
}

func (s *OpenAISIWCService) proxyURL(ctx context.Context, proxyID *int64) (string, error) {
	if proxyID == nil || s.proxyRepo == nil {
		return "", nil
	}
	proxy, err := s.proxyRepo.GetByID(ctx, *proxyID)
	if err != nil {
		return "", infraerrors.BadRequest("OPENAI_SIWC_PROXY_NOT_FOUND", "account proxy is unavailable")
	}
	if proxy == nil {
		return "", nil
	}
	return proxy.URL(), nil
}

func (s *OpenAISIWCService) tokenClient() (openAISIWCTokenClient, error) {
	client, ok := s.oauthClient.(openAISIWCTokenClient)
	if !ok {
		return nil, errors.New("SIWC token client is unavailable")
	}
	return client, nil
}

func (s *OpenAISIWCService) readSIWCGrant(ctx context.Context, id int64) (string, *siwcGrant, error) {
	if err := s.ready(); err != nil {
		return "", nil, err
	}
	ciphertext, err := s.repo.GetSIWCCredentials(ctx, id)
	if err != nil {
		return "", nil, errors.New("failed to read SIWC credentials")
	}
	if ciphertext == "" {
		return "", nil, nil
	}
	grant, ok := s.decodeSIWCGrant(ciphertext)
	if !ok {
		return ciphertext, nil, errSIWCGrantUnreadable
	}
	return ciphertext, grant, nil
}

func (s *OpenAISIWCService) SIWCStatus(ctx context.Context, id int64) (*OpenAISIWCStatus, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	account, err := s.accountFor(ctx, id)
	if err != nil {
		return nil, err
	}
	_, grant, err := s.readSIWCGrant(ctx, id)
	if errors.Is(err, errSIWCGrantUnreadable) {
		return &OpenAISIWCStatus{Enabled: account.IsSIWCEnabled(), NeedsReauth: true}, nil
	}
	if err != nil {
		return nil, err
	}
	status := &OpenAISIWCStatus{Enabled: account.IsSIWCEnabled()}
	if grant != nil {
		status.Bound = grant.AccessToken != "" && grant.RefreshToken != "" && openai.HasSIWCPermission(grant.Scope)
		status.ExpiresAt = grant.ExpiresAt
	}
	return status, nil
}

func (s *OpenAISIWCService) BeginSIWCAuthorization(ctx context.Context, id int64) (*OpenAIAuthURLResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	account, err := s.accountFor(ctx, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(account.GetCredential("email")) == "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_EMAIL_REQUIRED", "Set the account email before authorizing ChatGPT Plan")
	}
	proxy, err := s.proxyURL(ctx, account.ProxyID)
	if err != nil {
		return nil, err
	}
	host, previous, err := s.repo.SIWCRegistration(ctx, account.ID, "urn:uuid:"+uuid.NewString())
	if err != nil {
		return nil, errors.New("failed to prepare SIWC host registration")
	}
	clientID, hint := "", ""
	if previous != "" {
		if grant, ok := s.decodeSIWCGrant(previous); ok {
			clientID, hint = grant.ClientID, grant.IDToken
		} else {
			host, err = s.repo.ResetSIWCRegistration(ctx, account.ID, previous, "urn:uuid:"+uuid.NewString())
			if err != nil {
				return nil, infraerrors.Conflict("OPENAI_SIWC_ACCOUNT_CHANGED", "ChatGPT Plan registration changed; retry authorization")
			}
			slog.Warn("openai_siwc.unreadable_grant_reregister", "account_id", account.ID)
		}
	}
	state, err := openai.GenerateState()
	if err != nil {
		return nil, err
	}
	verifier, err := openai.GenerateCodeVerifier()
	if err != nil {
		return nil, err
	}
	nonce, err := openai.GenerateState()
	if err != nil {
		return nil, err
	}
	sessionID, err := openai.GenerateSessionID()
	if err != nil {
		return nil, err
	}
	s.sessions.Set(sessionID, &openai.OAuthSession{
		State:                   state,
		CodeVerifier:            verifier,
		ClientID:                clientID,
		ProxyURL:                proxy,
		RedirectURI:             openai.SIWCRedirectURI,
		CreatedAt:               time.Now(),
		SIWCAccountID:           account.ID,
		SIWCNonce:               nonce,
		SIWCHostID:              host,
		SIWCPreviousGrant:       previous,
		SIWCExpectedCredentials: account.Credentials,
	})
	return &OpenAIAuthURLResult{
		SessionID: sessionID,
		AuthURL:   openai.BuildSIWCAuthorizationURL(state, openai.GenerateCodeChallenge(verifier), nonce, host, clientID, hint, account.GetCredential("email")),
	}, nil
}

func (s *OpenAISIWCService) CompleteSIWCAuthorization(ctx context.Context, id int64, sessionID, callback string) error {
	if err := s.ready(); err != nil {
		return err
	}
	session, ok := s.sessions.Get(sessionID)
	if !ok || session.SIWCAccountID != id {
		return infraerrors.BadRequest("OPENAI_SIWC_SESSION_INVALID", "SIWC session expired or belongs to another account")
	}
	if len(callback) > maxOpenAISIWCCallbackURL {
		return infraerrors.BadRequest("OPENAI_SIWC_CALLBACK_INVALID", "Invalid SIWC callback")
	}
	u, err := url.Parse(strings.TrimSpace(callback))
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:1455" || u.Path != "/auth/callback" || u.RawPath != "" || u.User != nil || u.Fragment != "" {
		return infraerrors.BadRequest("OPENAI_SIWC_CALLBACK_INVALID", "Invalid SIWC callback")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return infraerrors.BadRequest("OPENAI_SIWC_CALLBACK_INVALID", "Invalid SIWC callback")
	}
	for _, key := range []string{"state", "code", "client_id", "error"} {
		if len(q[key]) > 1 {
			return infraerrors.BadRequest("OPENAI_SIWC_CALLBACK_INVALID", "Duplicate OAuth callback parameter")
		}
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(session.State)) != 1 {
		return infraerrors.BadRequest("OPENAI_SIWC_STATE_INVALID", "Invalid SIWC state")
	}
	if q.Get("error") != "" {
		s.sessions.Delete(sessionID)
		return infraerrors.BadRequest("OPENAI_SIWC_CONSENT_REQUIRED", "SIWC authorization was declined or requires user interaction")
	}
	clientID := q.Get("client_id")
	if session.ClientID != "" {
		if clientID != "" && clientID != session.ClientID {
			return infraerrors.BadRequest("OPENAI_SIWC_CLIENT_MISMATCH", "SIWC client changed")
		}
		clientID = session.ClientID
	}
	if clientID == "" || clientID == openai.SIWCDynamicClientID || q.Get("code") == "" {
		return infraerrors.BadRequest("OPENAI_SIWC_REGISTRATION_INCOMPLETE", "SIWC callback requires code and issued client ID")
	}
	consumed, valid := s.sessions.Take(sessionID)
	if !valid || consumed.State != session.State || consumed.SIWCAccountID != id {
		return infraerrors.Conflict("OPENAI_SIWC_SESSION_CONSUMED", "SIWC session was already used")
	}
	client, err := s.tokenClient()
	if err != nil {
		return err
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	token, identity, err := client.SIWCToken(exchangeCtx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {q.Get("code")},
		"code_verifier": {consumed.CodeVerifier},
		"redirect_uri":  {consumed.RedirectURI},
	}, consumed.ProxyURL, consumed.SIWCNonce)
	if err != nil {
		return err
	}
	if identity == nil || token.RefreshToken == "" {
		return errors.New("SIWC credentials are incomplete")
	}
	account, err := s.accountFor(ctx, id)
	if err != nil {
		return err
	}
	if err = validateSIWCIdentity(account, identity); err != nil {
		return err
	}
	if consumed.SIWCPreviousGrant != "" {
		if previous, ok := s.decodeSIWCGrant(consumed.SIWCPreviousGrant); ok && previous.Subject != identity.Subject {
			return errors.New("SIWC subscriber changed")
		}
	}
	grant := &siwcGrant{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		IDToken:      token.IDToken,
		ClientID:     clientID,
		HostID:       consumed.SIWCHostID,
		Subject:      identity.Subject,
		Email:        identity.Email,
		Workspace:    account.GetCredential("chatgpt_account_id"),
		Scope:        token.Scope,
		ExpiresAt:    time.Now().Unix() + token.ExpiresIn,
	}
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	ciphertext, err := s.encryptor.Encrypt(string(raw))
	if err != nil {
		return errors.New("failed to encrypt SIWC credentials")
	}
	persistCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	changed, err := s.repo.SaveSIWCCredentials(persistCtx, id, consumed.SIWCExpectedCredentials, consumed.SIWCPreviousGrant, ciphertext, true)
	if err != nil {
		return err
	}
	if !changed {
		return infraerrors.Conflict("OPENAI_SIWC_ACCOUNT_CHANGED", "Account or SIWC registration changed during authorization; retry")
	}
	return nil
}

func validateSIWCIdentity(account *Account, identity *openai.SIWCIdentity) error {
	if account == nil || identity == nil || strings.TrimSpace(identity.Subject) == "" {
		return errors.New("SIWC verified subscriber identity is missing")
	}
	email := strings.TrimSpace(account.GetCredential("email"))
	if email == "" || !strings.EqualFold(email, strings.TrimSpace(identity.Email)) {
		return infraerrors.Conflict("OPENAI_SIWC_EMAIL_MISMATCH", "SIWC subscriber email does not match the account")
	}
	return nil
}

var siwcRefreshLocks sync.Map

func lockSIWCRefresh(ctx context.Context, id int64, cache OpenAITokenCache) (func(), error) {
	actual, _ := siwcRefreshLocks.LoadOrStore(id, newContextMutex())
	mu, ok := actual.(*contextMutex)
	if !ok {
		return nil, errors.New("SIWC refresh lock is unavailable")
	}
	if err := mu.Lock(ctx); err != nil {
		return nil, err
	}
	key := "openai:siwc:account:" + strconv.FormatInt(id, 10)
	if cache != nil {
		acquired, err := cache.AcquireRefreshLock(ctx, key, 60*time.Second)
		if err != nil || !acquired {
			mu.Unlock()
			return nil, errors.New("SIWC refresh is busy; retry later")
		}
		return func() {
			defer mu.Unlock()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = cache.ReleaseRefreshLock(cleanup, key)
		}, nil
	}
	return mu.Unlock, nil
}

func (s *OpenAISIWCService) SIWCAccessToken(ctx context.Context, account *Account, cache OpenAITokenCache) (string, error) {
	return s.siwcAccessToken(ctx, account, cache, openAITokenRefreshSkew)
}

func (s *OpenAISIWCService) siwcAccessToken(ctx context.Context, account *Account, cache OpenAITokenCache, skew time.Duration) (string, error) {
	_, grant, err := s.readSIWCGrant(ctx, account.ID)
	if err != nil {
		return "", err
	}
	if grant == nil {
		return "", infraerrors.BadRequest("OPENAI_SIWC_AUTH_REQUIRED", "Authorize SIWC for this account first")
	}
	if err = validateSIWCGrant(account, grant); err != nil {
		return "", err
	}
	if grant.ExpiresAt > time.Now().Add(skew).Unix() {
		return grant.AccessToken, nil
	}
	unlock, err := lockSIWCRefresh(ctx, account.ID, cache)
	if err != nil {
		return "", err
	}
	defer unlock()
	refreshCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	previous, grant, err := s.readSIWCGrant(refreshCtx, account.ID)
	if err != nil || grant == nil {
		return "", errors.New("SIWC authorization is unavailable")
	}
	fresh, err := s.accountFor(refreshCtx, account.ID)
	if err != nil {
		return "", err
	}
	if siwcRefreshAccountPaused(fresh) {
		return "", siwcRefreshFailover("siwc_account_paused", GatewayFailureScopeAccount, NextAccountRetry)
	}
	if err = validateSIWCGrant(fresh, grant); err != nil {
		return "", err
	}
	if grant.ExpiresAt > time.Now().Add(skew).Unix() {
		return grant.AccessToken, nil
	}
	client, err := s.tokenClient()
	if err != nil {
		return "", err
	}
	proxy, err := s.proxyURL(refreshCtx, fresh.ProxyID)
	if err != nil {
		return "", err
	}
	token, identity, err := client.SIWCToken(refreshCtx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {grant.ClientID},
		"refresh_token": {grant.RefreshToken},
	}, proxy, "")
	if err != nil {
		return "", s.pauseSIWCRefreshFailure(ctx, fresh, previous, err)
	}
	if identity != nil {
		if identity.Subject != grant.Subject {
			return "", errors.New("SIWC refresh subscriber mismatch")
		}
		if err = validateSIWCIdentity(fresh, identity); err != nil {
			return "", err
		}
	}
	grant.AccessToken = token.AccessToken
	grant.ExpiresAt = time.Now().Unix() + token.ExpiresIn
	if token.RefreshToken != "" {
		grant.RefreshToken = token.RefreshToken
	}
	if token.IDToken != "" {
		grant.IDToken = token.IDToken
	}
	if token.Scope != "" {
		grant.Scope = token.Scope
	}
	raw, err := json.Marshal(grant)
	if err != nil {
		return "", err
	}
	replacement, err := s.encryptor.Encrypt(string(raw))
	if err != nil {
		return "", errors.New("failed to encrypt refreshed SIWC credentials")
	}
	persistCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	changed, err := s.repo.SaveSIWCCredentials(persistCtx, account.ID, fresh.Credentials, previous, replacement, false)
	if err != nil || !changed {
		return "", errors.New("SIWC credentials changed or could not be saved; retry later")
	}
	return grant.AccessToken, nil
}

func validateSIWCGrant(account *Account, grant *siwcGrant) error {
	if !openai.HasSIWCPermission(grant.Scope) || grant.AccessToken == "" || grant.RefreshToken == "" || grant.ClientID == "" {
		return errors.New("SIWC plan usage authorization is missing")
	}
	if account.GetCredential("chatgpt_account_id") != grant.Workspace {
		return errors.New("SIWC workspace no longer matches the account")
	}
	if email := strings.TrimSpace(account.GetCredential("email")); email == "" || !strings.EqualFold(email, strings.TrimSpace(grant.Email)) {
		return errors.New("SIWC email no longer matches the account")
	}
	return nil
}

func (s *OpenAISIWCService) rejectSIWCAccessToken(ctx context.Context, account *Account, token string, cache OpenAITokenCache) {
	if s == nil || account == nil || s.ready() != nil {
		return
	}
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	unlock, err := lockSIWCRefresh(markCtx, account.ID, cache)
	if err != nil {
		return
	}
	defer unlock()
	previous, grant, err := s.readSIWCGrant(markCtx, account.ID)
	if err != nil || grant == nil || grant.AccessToken != token {
		return
	}
	fresh, err := s.accountFor(markCtx, account.ID)
	if err != nil {
		return
	}
	grant.ExpiresAt = 0
	raw, err := json.Marshal(grant)
	if err != nil {
		return
	}
	ciphertext, err := s.encryptor.Encrypt(string(raw))
	if err != nil {
		return
	}
	_, _ = s.repo.SaveSIWCCredentials(markCtx, account.ID, fresh.Credentials, previous, ciphertext, false)
}
