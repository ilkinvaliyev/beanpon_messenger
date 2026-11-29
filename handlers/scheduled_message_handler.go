package handlers

// Scheduled DMs / "Mesajı planla" (Premium, 2026-11-29).
//
// A Premium (users.is_verified) sender writes a DM text now and the server sends it at
// `send_at`. Rows live in `scheduled_messages` (Laravel migration 2026_11_29_500000).
//
// Sending goes through MessageHandler.SendMessage itself, so a scheduled message passes
// every gate a typed one does (block, hidden mode, spam bans, conversation permission,
// encryption, WS fan-out, push, chat streak). The row id is the `client_message_id`, so a
// retry after a crash comes back as a duplicate instead of a second message.
//
// Text only: media links are not kept alive until a later send (the media GC may reclaim
// an upload that is not referenced by a message yet).
//
// API (JWT):
//   GET    /messages/scheduled?receiver_id=      my waiting + failed ones (soonest first)
//   POST   /messages/scheduled                   {receiver_id, text, send_at, reply_to_message_id?}
//   PUT    /messages/scheduled/:id               {text?, send_at?}
//   DELETE /messages/scheduled/:id
//   POST   /messages/scheduled/:id/send-now
// Refusals: {success:false, code}: PREMIUM_REQUIRED 403 · TEXT_INVALID / SCHEDULE_INVALID /
// SCHEDULE_LIMIT (+max) 422 · BLOCKED 403 · NOT_FOUND 404 · SENDING 409.
// WS to the sender: scheduled_message_sent {id, receiver_id, message_id},
// scheduled_message_failed {id, receiver_id, code}.

import (
	"beanpon_messenger/database"
	"beanpon_messenger/models"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	scheduledMinLead     = time.Minute
	scheduledMaxLead     = 30 * 24 * time.Hour
	scheduledMaxPending  = 50
	scheduledMaxChars    = 4000
	scheduledMaxAttempts = 5
	scheduledBatch       = 50
	scheduledTick        = 15 * time.Second
	scheduledStaleAfter  = 5 * time.Minute
	scheduledLockClass   = 7320
)

type ScheduledMessageHandler struct {
	messages *MessageHandler
}

func NewScheduledMessageHandler(messages *MessageHandler) *ScheduledMessageHandler {
	return &ScheduledMessageHandler{messages: messages}
}

var errScheduledRefused = errors.New("scheduled message refused")

func scheduledRefuse(c *gin.Context, status int, code string, extra gin.H) {
	body := gin.H{"success": false, "code": code}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(status, body)
}

func scheduledUserID(c *gin.Context) (uint, bool) {
	v, ok := c.Get("user_id")
	if !ok {
		return 0, false
	}
	id, ok := v.(uint)
	return id, ok && id > 0
}

func scheduledIsPremium(db *gorm.DB, uid uint) bool {
	var premium bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM users WHERE id = ? AND is_verified)`, uid).
		Scan(&premium).Error; err != nil {
		return false
	}
	return premium
}

// scheduledSendAtValid — at least a minute ahead (the apps offer ≥ 5 min), at most 30 days.
func scheduledSendAtValid(at, now time.Time) bool {
	return !at.Before(now.Add(scheduledMinLead)) && !at.After(now.Add(scheduledMaxLead))
}

func scheduledCleanText(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" || utf8.RuneCountInString(text) > scheduledMaxChars {
		return "", false
	}
	return text, true
}

func (h *ScheduledMessageHandler) view(r *models.ScheduledMessage) gin.H {
	text, err := h.messages.encryptionService.DecryptMessage(r.EncryptedText)
	if err != nil {
		text = ""
	}
	status := r.Status
	if status == models.ScheduledSending {
		status = models.ScheduledPending
	}
	return gin.H{
		"id":                  r.ID,
		"receiver_id":         r.ReceiverID,
		"text":                text,
		"send_at":             r.SendAt.UTC().Format(time.RFC3339),
		"status":              status,
		"fail_reason":         r.FailReason,
		"reply_to_message_id": r.ReplyToMessageID,
		"created_at":          r.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// ── List ────────────────────────────────────────────────────────────────────

func (h *ScheduledMessageHandler) List(c *gin.Context) {
	uid, ok := scheduledUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	q := database.DB.Where("sender_id = ? AND status IN ?", uid,
		[]string{models.ScheduledPending, models.ScheduledSending, models.ScheduledFailed})
	if rid := c.Query("receiver_id"); rid != "" {
		q = q.Where("receiver_id = ?", rid)
	}
	var rows []models.ScheduledMessage
	if err := q.Order("send_at ASC").Limit(100).Find(&rows).Error; err != nil {
		log.Printf("[scheduled] list user=%d FAILED: %v", uid, err)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	items := make([]gin.H, 0, len(rows))
	for i := range rows {
		items = append(items, h.view(&rows[i]))
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": items, "meta": gin.H{"max": scheduledMaxPending}})
}

// ── Create ──────────────────────────────────────────────────────────────────

func (h *ScheduledMessageHandler) Create(c *gin.Context) {
	uid, ok := scheduledUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		ReceiverID       uint    `json:"receiver_id"`
		Text             string  `json:"text"`
		SendAt           string  `json:"send_at"`
		ReplyToMessageID *string `json:"reply_to_message_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ReceiverID == 0 {
		scheduledRefuse(c, http.StatusUnprocessableEntity, "INVALID", nil)
		return
	}
	if !scheduledIsPremium(database.DB, uid) {
		scheduledRefuse(c, http.StatusForbidden, "PREMIUM_REQUIRED", nil)
		return
	}
	text, ok := scheduledCleanText(req.Text)
	if !ok {
		scheduledRefuse(c, http.StatusUnprocessableEntity, "TEXT_INVALID", nil)
		return
	}
	now := time.Now().UTC()
	sendAt, err := time.Parse(time.RFC3339, req.SendAt)
	if err != nil || !scheduledSendAtValid(sendAt.UTC(), now) {
		scheduledRefuse(c, http.StatusUnprocessableEntity, "SCHEDULE_INVALID", nil)
		return
	}
	if models.IsBlocked(database.DB, uid, req.ReceiverID) {
		scheduledRefuse(c, http.StatusForbidden, "BLOCKED", nil)
		return
	}
	if models.DMHiddenBlocked(database.DB, uid, req.ReceiverID) {
		scheduledRefuse(c, http.StatusNotFound, "NOT_FOUND", nil)
		return
	}
	encrypted, err := h.messages.encryptionService.EncryptMessage(text)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	var reply *string
	if req.ReplyToMessageID != nil && strings.TrimSpace(*req.ReplyToMessageID) != "" {
		v := strings.TrimSpace(*req.ReplyToMessageID)
		reply = &v
	}

	row := models.ScheduledMessage{
		ID:               uuid.New().String(),
		SenderID:         uid,
		ReceiverID:       req.ReceiverID,
		EncryptedText:    encrypted,
		ReplyToMessageID: reply,
		SendAt:           sendAt.UTC().Truncate(time.Second),
		Status:           models.ScheduledPending,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		if e := tx.Exec(`SELECT pg_advisory_xact_lock(?, ?)`, scheduledLockClass, uid).Error; e != nil {
			return e
		}
		var pending int64
		if e := tx.Model(&models.ScheduledMessage{}).
			Where("sender_id = ? AND status IN ?", uid, []string{models.ScheduledPending, models.ScheduledSending}).
			Count(&pending).Error; e != nil {
			return e
		}
		if pending >= scheduledMaxPending {
			return errScheduledRefused
		}
		return tx.Create(&row).Error
	})
	if errors.Is(err, errScheduledRefused) {
		scheduledRefuse(c, http.StatusUnprocessableEntity, "SCHEDULE_LIMIT", gin.H{"max": scheduledMaxPending})
		return
	}
	if err != nil {
		log.Printf("[scheduled] create user=%d FAILED: %v", uid, err)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"success": true, "data": h.view(&row)})
}

// ── Update ──────────────────────────────────────────────────────────────────

// Update — a new text and / or time for a row that has not gone out yet. A new time needs
// Premium (a lapsed account can still change the text, send it now or delete it); a failed
// row given a new time waits again.
func (h *ScheduledMessageHandler) Update(c *gin.Context) {
	uid, ok := scheduledUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		Text   *string `json:"text"`
		SendAt *string `json:"send_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.Text == nil && req.SendAt == nil) {
		scheduledRefuse(c, http.StatusUnprocessableEntity, "INVALID", nil)
		return
	}
	now := time.Now().UTC()
	updates := map[string]interface{}{"updated_at": now}
	if req.Text != nil {
		text, ok := scheduledCleanText(*req.Text)
		if !ok {
			scheduledRefuse(c, http.StatusUnprocessableEntity, "TEXT_INVALID", nil)
			return
		}
		encrypted, err := h.messages.encryptionService.EncryptMessage(text)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
			return
		}
		updates["encrypted_text"] = encrypted
	}
	if req.SendAt != nil {
		if !scheduledIsPremium(database.DB, uid) {
			scheduledRefuse(c, http.StatusForbidden, "PREMIUM_REQUIRED", nil)
			return
		}
		at, err := time.Parse(time.RFC3339, *req.SendAt)
		if err != nil || !scheduledSendAtValid(at.UTC(), now) {
			scheduledRefuse(c, http.StatusUnprocessableEntity, "SCHEDULE_INVALID", nil)
			return
		}
		updates["send_at"] = at.UTC().Truncate(time.Second)
		updates["status"] = models.ScheduledPending
		updates["attempts"] = 0
		updates["fail_reason"] = nil
	}

	var row models.ScheduledMessage
	code := ""
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if e := tx.Raw(`SELECT * FROM scheduled_messages WHERE id = ? AND sender_id = ? FOR UPDATE`,
			c.Param("id"), uid).Scan(&row).Error; e != nil {
			return e
		}
		switch {
		case row.ID == "":
			code = "NOT_FOUND"
			return errScheduledRefused
		case row.Status == models.ScheduledSending:
			code = "SENDING"
			return errScheduledRefused
		case row.Status == models.ScheduledSent:
			code = "NOT_FOUND"
			return errScheduledRefused
		case row.Status == models.ScheduledFailed && req.SendAt == nil:
			// A failed row only changes together with a new time.
			code = "SCHEDULE_INVALID"
			return errScheduledRefused
		}
		if e := tx.Model(&models.ScheduledMessage{}).Where("id = ?", row.ID).Updates(updates).Error; e != nil {
			return e
		}
		return tx.Where("id = ?", row.ID).First(&row).Error
	})
	if errors.Is(err, errScheduledRefused) {
		status := http.StatusNotFound
		switch code {
		case "SENDING":
			status = http.StatusConflict
		case "SCHEDULE_INVALID":
			status = http.StatusUnprocessableEntity
		}
		scheduledRefuse(c, status, code, nil)
		return
	}
	if err != nil {
		log.Printf("[scheduled] update user=%d FAILED: %v", uid, err)
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": h.view(&row)})
}

// ── Delete ──────────────────────────────────────────────────────────────────

func (h *ScheduledMessageHandler) Delete(c *gin.Context) {
	uid, ok := scheduledUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	res := database.DB.Where("id = ? AND sender_id = ? AND status IN ?", c.Param("id"), uid,
		[]string{models.ScheduledPending, models.ScheduledFailed}).Delete(&models.ScheduledMessage{})
	if res.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	if res.RowsAffected == 0 {
		var status string
		database.DB.Raw(`SELECT status FROM scheduled_messages WHERE id = ? AND sender_id = ?`,
			c.Param("id"), uid).Scan(&status)
		if status == models.ScheduledSending {
			scheduledRefuse(c, http.StatusConflict, "SENDING", nil)
			return
		}
		scheduledRefuse(c, http.StatusNotFound, "NOT_FOUND", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// ── Send now ────────────────────────────────────────────────────────────────

func (h *ScheduledMessageHandler) SendNow(c *gin.Context) {
	uid, ok := scheduledUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	now := time.Now().UTC()
	var rows []models.ScheduledMessage
	if err := database.DB.Raw(`UPDATE scheduled_messages
			SET status = 'sending', attempts = attempts + 1, updated_at = ?
		WHERE id = ? AND sender_id = ? AND status IN ('pending', 'failed')
		RETURNING *`, now, c.Param("id"), uid).Scan(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "code": "SERVER_ERROR"})
		return
	}
	if len(rows) == 0 {
		scheduledRefuse(c, http.StatusNotFound, "NOT_FOUND", nil)
		return
	}
	row := rows[0]
	sent, code, message := h.deliver(&row)
	if !sent {
		if code == "" {
			code = "SEND_FAILED"
		}
		scheduledRefuse(c, http.StatusConflict, code, nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": h.view(&row), "message": message})
}

// ── Worker ──────────────────────────────────────────────────────────────────

// Start — the sender loop (every 15 s). Rows are claimed with FOR UPDATE SKIP LOCKED in
// the same statement that marks them `sending`, so several instances never send one twice.
func (h *ScheduledMessageHandler) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(scheduledTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.runOnce()
			}
		}
	}()
}

func (h *ScheduledMessageHandler) runOnce() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[scheduled] worker panic: %v", r)
		}
	}()
	now := time.Now().UTC()
	// A row left `sending` by a crashed instance waits again (its id makes a resend a no-op).
	database.DB.Exec(`UPDATE scheduled_messages SET status = 'pending', updated_at = ?
		WHERE status = 'sending' AND updated_at < ?`, now, now.Add(-scheduledStaleAfter))

	var rows []models.ScheduledMessage
	if err := database.DB.Raw(`UPDATE scheduled_messages
			SET status = 'sending', attempts = attempts + 1, updated_at = ?
		WHERE id IN (
			SELECT id FROM scheduled_messages
			WHERE status = 'pending' AND send_at <= ?
			ORDER BY send_at
			LIMIT ?
			FOR UPDATE SKIP LOCKED)
		RETURNING *`, now, now, scheduledBatch).Scan(&rows).Error; err != nil {
		log.Printf("[scheduled] claim FAILED: %v", err)
		return
	}
	for i := range rows {
		h.deliver(&rows[i])
	}
}

// deliver — sends one claimed row through SendMessage and records the outcome. Returns
// whether it went out, the refusal code, and SendMessage's `data` body.
func (h *ScheduledMessageHandler) deliver(row *models.ScheduledMessage) (bool, string, interface{}) {
	now := time.Now().UTC()
	var alive bool
	database.DB.Raw(`SELECT EXISTS (SELECT 1 FROM users WHERE id = ? AND deleted_at IS NULL)`, row.SenderID).Scan(&alive)
	if !alive {
		h.fail(row, "SENDER_GONE", now)
		return false, "SENDER_GONE", nil
	}
	text, err := h.messages.encryptionService.DecryptMessage(row.EncryptedText)
	if err != nil || strings.TrimSpace(text) == "" {
		h.fail(row, "SEND_FAILED", now)
		return false, "SEND_FAILED", nil
	}
	payload := map[string]interface{}{
		"receiver_id":       row.ReceiverID,
		"text":              text,
		"client_message_id": row.ID,
	}
	if row.ReplyToMessageID != nil {
		payload["reply_to_message_id"] = *row.ReplyToMessageID
	}

	status, body := h.messages.sendAs(row.SenderID, payload)
	var parsed struct {
		Data map[string]interface{} `json:"data"`
	}
	_ = json.Unmarshal(body, &parsed)

	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		messageID, _ := parsed.Data["id"].(string)
		updates := map[string]interface{}{
			"status": models.ScheduledSent, "sent_at": now, "updated_at": now, "fail_reason": nil,
		}
		if messageID != "" {
			updates["message_id"] = messageID
		}
		database.DB.Model(&models.ScheduledMessage{}).Where("id = ?", row.ID).Updates(updates)
		row.Status = models.ScheduledSent
		h.messages.wsHub.SendToUser(row.SenderID, "scheduled_message_sent", map[string]interface{}{
			"id": row.ID, "receiver_id": row.ReceiverID, "message_id": messageID,
		})
		return true, "", parsed.Data
	case status >= 500 || status == 0:
		// Our own failure: try again soon (also after "send now"), until the attempts run out.
		if row.Attempts >= scheduledMaxAttempts {
			h.fail(row, "SEND_FAILED", now)
		} else {
			h.retryLater(row, now)
		}
		return false, "SEND_FAILED", nil
	default:
		code := "NOT_ALLOWED"
		switch status {
		case http.StatusNotFound:
			code = "NOT_FOUND"
		case http.StatusTooManyRequests:
			code = "RESTRICTED"
		case http.StatusBadRequest, http.StatusConflict:
			code = "INVALID"
		}
		h.fail(row, code, now)
		return false, code, nil
	}
}

// retryLater — a server error: the row waits again, a minute per attempt later.
func (h *ScheduledMessageHandler) retryLater(row *models.ScheduledMessage, now time.Time) {
	next := now.Add(time.Duration(row.Attempts) * time.Minute)
	database.DB.Model(&models.ScheduledMessage{}).Where("id = ?", row.ID).Updates(map[string]interface{}{
		"status": models.ScheduledPending, "send_at": next, "updated_at": now,
	})
}

func (h *ScheduledMessageHandler) fail(row *models.ScheduledMessage, code string, now time.Time) {
	database.DB.Model(&models.ScheduledMessage{}).Where("id = ?", row.ID).Updates(map[string]interface{}{
		"status": models.ScheduledFailed, "fail_reason": code, "updated_at": now,
	})
	row.Status = models.ScheduledFailed
	row.FailReason = &code
	h.messages.wsHub.SendToUser(row.SenderID, "scheduled_message_failed", map[string]interface{}{
		"id": row.ID, "receiver_id": row.ReceiverID, "code": code,
	})
}

// sendAs — runs SendMessage in-process as `senderID` (the scheduled sender). Same code path
// as a typed message; nothing here knows the send rules.
func (h *MessageHandler) sendAs(senderID uint, payload map[string]interface{}) (int, []byte) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, err := http.NewRequest(http.MethodPost, "/api/v1/messages", bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	c.Set("user_id", senderID)
	h.SendMessage(c)
	return w.Code, w.Body.Bytes()
}
