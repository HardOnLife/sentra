package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Email represents an outgoing SMTP message trapped locally by Sentra.
type Email struct {
	ID         int64
	Sender     string
	Recipient  string
	Subject    string
	BodyText   string
	RawHeaders string
	ReceivedAt string
	IsRead     bool
}

// ListEmails returns all captured local emails ordered newest first.
func (s *Store) ListEmails() ([]Email, error) {
	rows, err := s.db.Query(`
		SELECT id, sender, recipient, subject, body_text,
		       raw_headers, received_at, is_read
		FROM emails
		ORDER BY id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("query emails: %w", err)
	}
	defer rows.Close()

	var list []Email
	for rows.Next() {
		var msg Email
		var isRead int
		err := rows.Scan(
			&msg.ID, &msg.Sender, &msg.Recipient, &msg.Subject,
			&msg.BodyText, &msg.RawHeaders, &msg.ReceivedAt, &isRead,
		)
		if err != nil {
			return nil, fmt.Errorf("scan email row: %w", err)
		}
		msg.IsRead = isRead == 1
		list = append(list, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate email rows: %w", err)
	}

	return list, nil
}

// GetEmail fetches a single captured email by ID.
func (s *Store) GetEmail(id int64) (*Email, error) {
	row := s.db.QueryRow(`
		SELECT id, sender, recipient, subject, body_text,
		       raw_headers, received_at, is_read
		FROM emails
		WHERE id = ?
	`, id)

	var msg Email
	var isRead int
	err := row.Scan(
		&msg.ID, &msg.Sender, &msg.Recipient, &msg.Subject,
		&msg.BodyText, &msg.RawHeaders, &msg.ReceivedAt, &isRead,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get email %d: %w", id, err)
	}

	msg.IsRead = isRead == 1
	return &msg, nil
}

// InsertEmail stores a newly intercepted SMTP message.
func (s *Store) InsertEmail(msg Email) (int64, error) {
	res, err := s.db.Exec(`
		INSERT INTO emails (
			sender, recipient, subject, body_text,
			raw_headers, received_at, is_read
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		msg.Sender, msg.Recipient, msg.Subject, msg.BodyText,
		msg.RawHeaders, msg.ReceivedAt, boolToInt(msg.IsRead),
	)
	if err != nil {
		return 0, fmt.Errorf("insert email: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("retrieve email id: %w", err)
	}
	return id, nil
}

// MarkEmailRead marks a specific message as read.
func (s *Store) MarkEmailRead(id int64) error {
	_, err := s.db.Exec(`UPDATE emails SET is_read = 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("mark email %d read: %w", id, err)
	}
	return nil
}

// UnreadEmailCount returns the count of unread messages in the local inbox.
func (s *Store) UnreadEmailCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM emails WHERE is_read = 0`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count unread emails: %w", err)
	}
	return count, nil
}

// DeleteEmail deletes a single message by ID.
func (s *Store) DeleteEmail(id int64) error {
	_, err := s.db.Exec(`DELETE FROM emails WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete email %d: %w", id, err)
	}
	return nil
}

// ClearEmails purges all messages from the local SMTP inbox.
func (s *Store) ClearEmails() error {
	_, err := s.db.Exec(`DELETE FROM emails`)
	if err != nil {
		return fmt.Errorf("clear emails: %w", err)
	}
	return nil
}