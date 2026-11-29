package models

import "time"

// ScheduledMessage — a DM text a Premium sender wrote earlier, sent by the server at
// SendAt ("Mesajı planla", 2026-11-29). Table `scheduled_messages` (Laravel migration
// 2026_11_29_500000). The ID doubles as the `client_message_id` of the message it becomes.
type ScheduledMessage struct {
	ID               string     `gorm:"column:id;primaryKey"`
	SenderID         uint       `gorm:"column:sender_id"`
	ReceiverID       uint       `gorm:"column:receiver_id"`
	EncryptedText    string     `gorm:"column:encrypted_text"`
	ReplyToMessageID *string    `gorm:"column:reply_to_message_id"`
	SendAt           time.Time  `gorm:"column:send_at"`
	Status           string     `gorm:"column:status"`
	Attempts         int        `gorm:"column:attempts"`
	FailReason       *string    `gorm:"column:fail_reason"`
	MessageID        *string    `gorm:"column:message_id"`
	SentAt           *time.Time `gorm:"column:sent_at"`
	CreatedAt        time.Time  `gorm:"column:created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at"`
}

func (ScheduledMessage) TableName() string { return "scheduled_messages" }

// Scheduled message statuses.
const (
	ScheduledPending = "pending"
	ScheduledSending = "sending"
	ScheduledSent    = "sent"
	ScheduledFailed  = "failed"
)
