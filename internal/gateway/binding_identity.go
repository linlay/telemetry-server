package gateway

import (
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The configured EIAM ID token has no typ header and a single login audience.
// Access and project tokens must never be usable as desktop identities.
func (cfg *Config) bindingEmployee(raw string, now time.Time) (string, bool) {
	if cfg.EmployeeClaim == "" {
		return "", false
	}
	c := jwt.MapClaims{}
	token := verifyJWT(raw, c, cfg.BindingPublicKey, cfg.BindingIssuer, cfg.BindingAudience, now)
	if token == nil {
		return "", false
	}
	aud, _ := c.GetAudience()
	_, typed := token.Header["typ"]
	_, scoped := c["scope"]
	_, project := c["project_id"]
	azp, authorizedParty := c["azp"]
	if typed || scoped || project || len(aud) != 1 || (authorizedParty && azp != cfg.BindingAudience) {
		return "", false
	}
	id, _ := c[cfg.EmployeeClaim].(string)
	return id, true
}
