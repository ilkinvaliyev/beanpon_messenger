// The request signature of piokio_game's "a table is looking for players"
// signal. Twin of piokio_game `alert/alert.go` — change both together.
//
//	X-Game-Ts:   unix seconds
//	X-Game-Sign: base64url(HMAC-SHA256(secret, "galert1." + ts + "." + body))
//
// The secret is the services' shared JWT secret; the "galert1." prefix makes
// it impossible to pass a user JWT or a game-chat ticket for this signature.

package gamealert

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"time"
)

const (
	signPrefix = "galert1."
	// signSkew — how far the sender's clock may be from ours.
	signSkew = 90 * time.Second
)

func sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signPrefix + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verify — the signature matches and the timestamp is fresh.
func verify(secret, tsHeader, sig string, body []byte, now time.Time) bool {
	if secret == "" || sig == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(ts, 0)); d > signSkew || d < -signSkew {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(sign(secret, ts, body)))
}
