// Package gamealert — "a table is looking for players" notifications.
//
// Someone who does not open the app has no idea who is looking for players.
// Here a user switches a bell on per game (off by default) and picks whose
// tables count: everyone's, or only friends' (both follow each other). They
// may also set quiet hours on their own clock. piokio_game signals an open
// table that has been waiting for a while; this package decides who hears of
// it and sends the push. Contract: docs/GAME_ALERTS.md.
//
// Limits, so nobody is flooded: one push per game per hour and five a day per
// user, one announcement per table, at most `fanOut` people per table
// (friends first). Blocks either way, paused notifications and quiet hours
// are respected. A code-only or offline table never reaches this package.
package gamealert

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	ScopeAll     = "all"
	ScopeFriends = "friends"
	ScopeOff     = "off"

	perGameEvery = time.Hour
	perDayMax    = 5
	fanOut       = 300
	// tableEvery — one announcement per table in this window (a second signal
	// for the same code is dropped).
	tableEvery = 30 * time.Minute

	defaultQuietFrom = 23 * 60
	defaultQuietTo   = 9 * 60
)

// Config — what the module needs from the messenger config.
type Config struct {
	Secret     string // shared JWT secret (signature of piokio_game's signal)
	CloudToken string // Laravel cloud API key (push)
	BackendURL string // Laravel cloud base, e.g. https://api.beanpon.com/api/cloud
}

type Module struct {
	db      *gorm.DB
	cfg     Config
	http    *http.Client
	pushSem chan struct{}

	mu   sync.Mutex
	seen map[string]time.Time // game:code → announced at
}

func New(db *gorm.DB, cfg Config) *Module {
	return &Module{
		db:      db,
		cfg:     cfg,
		http:    &http.Client{Timeout: 10 * time.Second},
		pushSem: make(chan struct{}, 8),
		seen:    make(map[string]time.Time),
	}
}

// RegisterRoutes mounts the user endpoints on the JWT-protected /api/v1 group
// and piokio_game's signal on the bare router (it carries its own signature,
// so it is NOT behind X-Internal-Secret).
func (m *Module) RegisterRoutes(api *gin.RouterGroup, root gin.IRoutes) {
	g := api.Group("/game-alerts")
	g.GET("", m.handleGet)
	g.PUT("/games/:game", m.handleSetGame)
	g.PUT("/quiet", m.handleSetQuiet)

	root.POST("/internal/game-alerts/seek", m.handleSeek)
}

// Start — the hourly clean-up of the delivery log. Stops with ctx.
func (m *Module) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				func() {
					defer func() { _ = recover() }()
					m.db.Exec(`DELETE FROM game_alert_log WHERE created_at < NOW() - INTERVAL '2 days'`)
				}()
			}
		}
	}()
	log.Println("🔔 game alerts module started")
}

// MARK: - User endpoints

func userID(c *gin.Context) int64 {
	v, ok := c.Get("user_id")
	if !ok {
		return 0
	}
	switch t := v.(type) {
	case uint:
		return int64(t)
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	}
	return 0
}

func fail(c *gin.Context, status int, code string) {
	c.JSON(status, gin.H{"error": code, "code": code})
}

type quietView struct {
	On   bool `json:"on"`
	From int  `json:"from"` // minutes of the day, the user's own clock
	To   int  `json:"to"`
}

type settingsView struct {
	Supported []string          `json:"supported"`
	Games     map[string]string `json:"games"` // game → all | friends (absent = off)
	Quiet     quietView         `json:"quiet"`
}

func (m *Module) settings(uid int64) (settingsView, error) {
	out := settingsView{
		Supported: Games,
		Games:     map[string]string{},
		Quiet:     quietView{From: defaultQuietFrom, To: defaultQuietTo},
	}
	var subs []struct {
		Game  string
		Scope string
	}
	if err := m.db.Raw(`SELECT game, scope FROM game_alert_subs WHERE user_id = ?`, uid).Scan(&subs).Error; err != nil {
		return out, err
	}
	for _, s := range subs {
		if knownGame(s.Game) && (s.Scope == ScopeAll || s.Scope == ScopeFriends) {
			out.Games[s.Game] = s.Scope
		}
	}
	var prefs []struct {
		QuietOn   bool
		QuietFrom int
		QuietTo   int
	}
	if err := m.db.Raw(`SELECT quiet_on, quiet_from, quiet_to FROM game_alert_prefs WHERE user_id = ?`, uid).Scan(&prefs).Error; err != nil {
		return out, err
	}
	if len(prefs) > 0 {
		out.Quiet = quietView{On: prefs[0].QuietOn, From: prefs[0].QuietFrom, To: prefs[0].QuietTo}
	}
	return out, nil
}

func (m *Module) respondSettings(c *gin.Context, uid int64) {
	view, err := m.settings(uid)
	if err != nil {
		// The tables are not there yet (migration not run): the apps hide the bell.
		fail(c, http.StatusServiceUnavailable, "ALERTS_UNAVAILABLE")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": view})
}

// GET /game-alerts
func (m *Module) handleGet(c *gin.Context) {
	uid := userID(c)
	if uid <= 0 {
		fail(c, http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	m.respondSettings(c, uid)
}

// saveZone keeps the user's time zone current (sent with every write).
func (m *Module) saveZone(uid int64, tz string) {
	if !validZone(tz) {
		return
	}
	m.db.Exec(`INSERT INTO game_alert_prefs (user_id, quiet_on, quiet_from, quiet_to, tz, updated_at)
		VALUES (?, false, ?, ?, ?, NOW())
		ON CONFLICT (user_id) DO UPDATE SET tz = EXCLUDED.tz, updated_at = NOW()`,
		uid, defaultQuietFrom, defaultQuietTo, tz)
}

// PUT /game-alerts/games/:game  { "scope": "all" | "friends" | "off", "tz": "Asia/Baku" }
func (m *Module) handleSetGame(c *gin.Context) {
	uid := userID(c)
	if uid <= 0 {
		fail(c, http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	game := c.Param("game")
	var in struct {
		Scope string `json:"scope"`
		TZ    string `json:"tz"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || !knownGame(game) {
		fail(c, http.StatusUnprocessableEntity, "INVALID_INPUT")
		return
	}
	var err error
	switch in.Scope {
	case ScopeOff:
		err = m.db.Exec(`DELETE FROM game_alert_subs WHERE user_id = ? AND game = ?`, uid, game).Error
	case ScopeAll, ScopeFriends:
		err = m.db.Exec(`INSERT INTO game_alert_subs (user_id, game, scope, created_at, updated_at)
			VALUES (?, ?, ?, NOW(), NOW())
			ON CONFLICT (user_id, game) DO UPDATE SET scope = EXCLUDED.scope, updated_at = NOW()`,
			uid, game, in.Scope).Error
	default:
		fail(c, http.StatusUnprocessableEntity, "INVALID_INPUT")
		return
	}
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "ALERTS_UNAVAILABLE")
		return
	}
	m.saveZone(uid, in.TZ)
	m.respondSettings(c, uid)
}

// PUT /game-alerts/quiet  { "on": true, "from": 1380, "to": 540, "tz": "Asia/Baku" }
func (m *Module) handleSetQuiet(c *gin.Context) {
	uid := userID(c)
	if uid <= 0 {
		fail(c, http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	var in struct {
		On   bool   `json:"on"`
		From int    `json:"from"`
		To   int    `json:"to"`
		TZ   string `json:"tz"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.From < 0 || in.From > 1439 || in.To < 0 || in.To > 1439 {
		fail(c, http.StatusUnprocessableEntity, "INVALID_INPUT")
		return
	}
	tz := in.TZ
	if !validZone(tz) {
		tz = "UTC"
	}
	if err := m.db.Exec(`INSERT INTO game_alert_prefs (user_id, quiet_on, quiet_from, quiet_to, tz, updated_at)
		VALUES (?, ?, ?, ?, ?, NOW())
		ON CONFLICT (user_id) DO UPDATE SET quiet_on = EXCLUDED.quiet_on, quiet_from = EXCLUDED.quiet_from,
			quiet_to = EXCLUDED.quiet_to, tz = EXCLUDED.tz, updated_at = NOW()`,
		uid, in.On, in.From, in.To, tz).Error; err != nil {
		fail(c, http.StatusServiceUnavailable, "ALERTS_UNAVAILABLE")
		return
	}
	m.respondSettings(c, uid)
}

// MARK: - piokio_game's signal

type seekEvent struct {
	Game  string `json:"game"`
	Code  string `json:"code"`
	UID   int64  `json:"uid"`
	Name  string `json:"name"`
	Mode  string `json:"mode"`
	Seats int    `json:"seats"`
	Taken int    `json:"taken"`
}

// POST /internal/game-alerts/seek — signed by piokio_game (see sign.go).
func (m *Module) handleSeek(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil || !verify(m.cfg.Secret, c.GetHeader("X-Game-Ts"), c.GetHeader("X-Game-Sign"), body, time.Now()) {
		fail(c, http.StatusUnauthorized, "BAD_SIGNATURE")
		return
	}
	var ev seekEvent
	if json.Unmarshal(body, &ev) != nil || !knownGame(ev.Game) || ev.UID <= 0 || ev.Code == "" ||
		len(ev.Code) > 16 || ev.Seats <= ev.Taken || ev.Taken < 0 {
		fail(c, http.StatusUnprocessableEntity, "INVALID_INPUT")
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
	go m.announce(ev)
}

type recipient struct {
	UserID    int64
	QuietOn   bool
	QuietFrom int
	QuietTo   int
	Tz        string
}

// announce — who hears of this table, then the pushes. Runs in its own
// goroutine; a panic here must never take messenger down.
func (m *Module) announce(ev seekEvent) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[game-alerts] announce panic: %v", r)
		}
	}()
	now := time.Now()
	key := ev.Game + ":" + ev.Code
	m.mu.Lock()
	for k, at := range m.seen {
		if now.Sub(at) > tableEvery {
			delete(m.seen, k)
		}
	}
	if _, dup := m.seen[key]; dup {
		m.mu.Unlock()
		return
	}
	m.seen[key] = now
	m.mu.Unlock()

	// Friend = both follow each other. Out: the host, a block either way,
	// anyone who already got this game within the hour or five pushes today.
	const friend = `(EXISTS (SELECT 1 FROM follows a WHERE a.follower_id = s.user_id AND a.following_id = @host AND a.status = 'accepted')
		AND EXISTS (SELECT 1 FROM follows b WHERE b.follower_id = @host AND b.following_id = s.user_id AND b.status = 'accepted'))`
	var list []recipient
	err := m.db.Raw(`SELECT s.user_id, COALESCE(p.quiet_on, false) AS quiet_on, COALESCE(p.quiet_from, 0) AS quiet_from,
			COALESCE(p.quiet_to, 0) AS quiet_to, COALESCE(p.tz, 'UTC') AS tz
		FROM game_alert_subs s
		LEFT JOIN game_alert_prefs p ON p.user_id = s.user_id
		WHERE s.game = @game AND s.user_id <> @host
		  AND (s.scope = 'all' OR `+friend+`)
		  AND NOT EXISTS (SELECT 1 FROM user_blocks ub
			WHERE (ub.blocker_id = s.user_id AND ub.blocked_id = @host) OR (ub.blocker_id = @host AND ub.blocked_id = s.user_id))
		  AND NOT EXISTS (SELECT 1 FROM game_alert_log l
			WHERE l.user_id = s.user_id AND l.game = s.game AND l.created_at > @hourAgo)
		  AND (SELECT COUNT(*) FROM game_alert_log d
			WHERE d.user_id = s.user_id AND d.created_at > @dayAgo) < @dayMax
		ORDER BY `+friend+` DESC, random()
		LIMIT @limit`,
		map[string]any{
			"game": ev.Game, "host": ev.UID, "hourAgo": now.Add(-perGameEvery), "dayAgo": now.Add(-24 * time.Hour),
			"dayMax": perDayMax, "limit": fanOut,
		}).Scan(&list).Error
	if err != nil {
		log.Printf("[game-alerts] recipients (%s): %v", ev.Game, err)
		return
	}
	name := strings.TrimSpace(ev.Name)
	if name == "" {
		return
	}
	sent := 0
	for _, r := range list {
		if r.QuietOn && inQuiet(now, r.Tz, r.QuietFrom, r.QuietTo) {
			continue
		}
		// The log row first: it is what the limits read, and a second signal
		// racing this one then finds it.
		if err := m.db.Exec(`INSERT INTO game_alert_log (user_id, game, code, created_at) VALUES (?, ?, ?, NOW())`,
			r.UserID, ev.Game, ev.Code).Error; err != nil {
			log.Printf("[game-alerts] log: %v", err)
			return
		}
		sent++
		go m.push(r.UserID, ev, name)
	}
	if sent > 0 {
		log.Printf("[game-alerts] %s %s → %d", ev.Game, ev.Code, sent)
	}
}

// push — one push via Laravel FcmController (/notification/send, no history).
func (m *Module) push(uid int64, ev seekEvent, name string) {
	defer func() { _ = recover() }()
	if uid <= 0 || m.cfg.CloudToken == "" || m.cfg.BackendURL == "" {
		return
	}
	m.pushSem <- struct{}{}
	defer func() { <-m.pushSem }()

	var paused bool
	m.db.Raw(`SELECT EXISTS (SELECT 1 FROM user_notification_pauses WHERE user_id = ? AND paused_until > NOW())`, uid).Scan(&paused)
	if paused {
		return
	}
	var lang string
	m.db.Raw(`SELECT COALESCE(lang, '') FROM fcm_tokens WHERE user_id = ? AND is_active = true ORDER BY id DESC LIMIT 1`, uid).Scan(&lang)
	title, body := renderPush(normalizeLang(lang), ev.Game, name, strconv.Itoa(ev.Taken), strconv.Itoa(ev.Seats))
	payload := map[string]any{
		"user_id": uid,
		"title":   title,
		"body":    body,
		"data": map[string]string{
			"route": "game_table", "notification_type": "game_seek", "type": "game_seek",
			"game": ev.Game, "code": ev.Code,
		},
		"save_history": false,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(m.cfg.BackendURL, "/")+"/notification/send", bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", m.cfg.CloudToken)
	resp, err := m.http.Do(req)
	if err != nil {
		log.Printf("[game-alerts] push → %d: %v", uid, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError {
		// 500 = the user has no active device (FcmService throws) — normal.
		log.Printf("[game-alerts] push → %d: HTTP %d", uid, resp.StatusCode)
	}
}
