package oxly

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// Platform covers login and account. One login is valid on every network of the same environment.
type Platform struct {
	HTTP     *HTTP // also for other platform endpoints: news, staking, listing, launchpad, airdrop
	setToken func(string)
}

// MessageSigner signs the login text. EVM: personal_sign, 0x hex. Solana: ed25519, base58.
type MessageSigner func(message string) (string, error)

// Login signs in with a wallet. The token is valid for 24 hours and is stored in the client. No transaction, no gas.
func (p *Platform) Login(ctx context.Context, address string, sign MessageSigner) (*Session, error) {
	return p.LoginWithReferral(ctx, address, sign, "")
}

// LoginWithReferral is Login with a referral code, which only counts for a new account.
func (p *Platform) LoginWithReferral(ctx context.Context, address string, sign MessageSigner, code string) (*Session, error) {
	body, err := p.signed(ctx, "/api/v2/auth/nonce", address, sign, false)
	if err != nil {
		return nil, err
	}
	if code != "" {
		body["referral_code"] = code
	}
	return p.session(ctx, http.MethodPost, "/api/v2/auth/verify", body, false)
}

func (p *Platform) Me(ctx context.Context) (out User, err error) {
	err = p.HTTP.Do(ctx, http.MethodGet, "/api/v2/user/me", nil, nil, true, &out)
	return
}

// LinkWallet adds another wallet (EVM or Solana) to the logged-in account. sign is the new wallet's signer.
func (p *Platform) LinkWallet(ctx context.Context, address string, sign MessageSigner) (*Session, error) {
	body, err := p.signed(ctx, "/api/v2/user/wallets/nonce", address, sign, true)
	if err != nil {
		return nil, err
	}
	return p.session(ctx, http.MethodPost, "/api/v2/user/wallets", body, true)
}

func (p *Platform) UnlinkWallet(ctx context.Context, address string) (*Session, error) {
	return p.session(ctx, http.MethodDelete, "/api/v2/user/wallets/"+url.PathEscape(address), nil, true)
}

// Networks returns all networks of this environment with their addresses.
func (p *Platform) Networks(ctx context.Context) (out []NetworkInfo, err error) {
	err = p.HTTP.Get(ctx, "/api/v2/public/blockchains", nil, &out)
	return
}

func (p *Platform) signed(ctx context.Context, path, address string, sign MessageSigner, auth bool) (map[string]string, error) {
	var n struct{ Address, Nonce, Message string }
	if err := p.HTTP.Do(ctx, http.MethodGet, path, url.Values{"address": {address}}, nil, auth, &n); err != nil {
		return nil, err
	}
	// Refuse to sign anything that is not the login text for this nonce.
	if n.Nonce == "" || !strings.Contains(n.Message, n.Nonce) || !strings.EqualFold(n.Address, address) {
		return nil, Errorf("invalid_response", "the server sent an unexpected login message")
	}
	sig, err := sign(n.Message)
	if err != nil {
		return nil, err
	}
	return map[string]string{"address": address, "signature": sig}, nil
}

func (p *Platform) session(ctx context.Context, method, path string, body map[string]string, auth bool) (*Session, error) {
	var s Session
	var payload any
	if body != nil {
		payload = body
	}
	if err := p.HTTP.Do(ctx, method, path, nil, payload, auth, &s); err != nil {
		return nil, err
	}
	if s.Token == "" {
		return nil, Errorf("invalid_response", "the server sent no token")
	}
	p.setToken(s.Token)
	return &s, nil
}
