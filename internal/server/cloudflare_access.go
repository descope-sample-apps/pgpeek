package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// CloudflareAccessVerifier verifies the Cf-Access-Jwt-Assertion header that
// Cloudflare Access forwards to the origin.
type CloudflareAccessVerifier struct {
	verifier *oidc.IDTokenVerifier
	aud      []string
}

// NewCloudflareAccessVerifier verifies tokens issued by https://<teamDomain>,
// signed by its /cdn-cgi/access/certs keys (cached by go-oidc), and carrying
// at least one of the given application AUD tags.
func NewCloudflareAccessVerifier(ctx context.Context, teamDomain string, aud []string) *CloudflareAccessVerifier {
	issuer := "https://" + teamDomain
	return newCloudflareAccessVerifier(ctx, issuer, issuer+"/cdn-cgi/access/certs", aud)
}

func newCloudflareAccessVerifier(ctx context.Context, issuer, certsURL string, aud []string) *CloudflareAccessVerifier {
	keySet := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, newMCPAuthHTTPClient()), certsURL)
	return &CloudflareAccessVerifier{
		// Audience is checked against the AUD list below; go-oidc only accepts one.
		verifier: oidc.NewVerifier(issuer, keySet, &oidc.Config{SkipClientIDCheck: true}),
		aud:      slices.Clone(aud),
	}
}

var errCloudflareAccessIdentity = errors.New("cloudflare access token has no identity")

// verify returns the user email, or the service token common_name.
func (v *CloudflareAccessVerifier) verify(ctx context.Context, raw string) (string, error) {
	token, err := v.verifier.Verify(ctx, raw)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(token.Audience, func(a string) bool { return slices.Contains(v.aud, a) }) {
		return "", errors.New("cloudflare access token audience mismatch")
	}
	var claims struct {
		Email      string `json:"email"`
		CommonName string `json:"common_name"`
	}
	if err := token.Claims(&claims); err != nil {
		return "", err
	}
	if email := strings.TrimSpace(claims.Email); email != "" {
		return email, nil
	}
	if name := strings.TrimSpace(claims.CommonName); name != "" {
		return name, nil
	}
	return "", errCloudflareAccessIdentity
}

type currentUserKey struct{}

func withCurrentUser(r *http.Request, u currentUser) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), currentUserKey{}, u))
}

func currentUserFromContext(ctx context.Context) (currentUser, bool) {
	u, ok := ctx.Value(currentUserKey{}).(currentUser)
	return u, ok
}
