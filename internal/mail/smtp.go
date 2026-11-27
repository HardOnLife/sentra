package mail

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"sentra/internal/config"
	"sentra/internal/store"
)

// SMTPServer runs a local RFC 5321 mail trap on 127.0.0.1:SMTPPort.
type SMTPServer struct {
	cfg       *config.Config
	store     *store.Store
	listener  net.Listener
	onReceive func()

	mu      sync.Mutex
	running bool
}

// NewSMTPServer constructs a local SMTP mail catcher.
func NewSMTPServer(cfg *config.Config, st *store.Store) *SMTPServer {
	return &SMTPServer{
		cfg:   cfg,
		store: st,
	}
}

// SetOnReceive registers a callback invoked whenever a new message is stored.
func (s *SMTPServer) SetOnReceive(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onReceive = fn
}

// Start binds the TCP listener on 127.0.0.1 and begins accepting SMTP sessions.
func (s *SMTPServer) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return nil
	}

	addr := fmt.Sprintf("127.0.0.1:%d", s.cfg.SMTPPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("bind SMTP catcher on %s: %w", addr, err)
	}

	s.listener = ln
	s.running = true

	go s.acceptLoop(ln)
	return nil
}

// Stop closes the SMTP TCP listener cleanly.
func (s *SMTPServer) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running || s.listener == nil {
		return nil
	}
	s.running = false
	return s.listener.Close()
}

// SendTestProbe delivers a synthetic transactional email through the local SMTP listener.
func (s *SMTPServer) SendTestProbe() error {
	addr := fmt.Sprintf("127.0.0.1:%d", s.cfg.SMTPPort)
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return fmt.Errorf("connect to local SMTP server %s: %w", addr, err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)

	expectReply := func() error {
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return readErr
			}
			if len(line) >= 4 && line[3] == ' ' {
				if strings.HasPrefix(line, "4") || strings.HasPrefix(line, "5") {
					return fmt.Errorf("SMTP error: %s", strings.TrimSpace(line))
				}
				return nil
			}
		}
	}

	if err := expectReply(); err != nil {
		return err
	}

	commands := []string{
		"EHLO localhost",
		"MAIL FROM:<noreply@sentra.test>",
		"RCPT TO:<developer@sentra.test>",
		"DATA",
	}

	for _, cmd := range commands {
		if _, err := fmt.Fprintf(conn, "%s\r\n", cmd); err != nil {
			return err
		}
		if err := expectReply(); err != nil {
			return err
		}
	}

	rawBody := strings.Join([]string{
		"From: Sentra Mail Inspector <noreply@sentra.test>",
		"To: Local Developer <developer@sentra.test>",
		fmt.Sprintf("Date: %s", time.Now().Format(time.RFC1123Z)),
		"Subject: Sentra Local SMTP Verification",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"This message was captured locally by Sentra's embedded SMTP server.",
		fmt.Sprintf("Listener: 127.0.0.1:%d", s.cfg.SMTPPort),
		".",
	}, "\r\n") + "\r\n"

	if _, err := io.WriteString(conn, rawBody); err != nil {
		return err
	}
	if err := expectReply(); err != nil {
		return err
	}

	_, _ = io.WriteString(conn, "QUIT\r\n")
	return nil
}

func (s *SMTPServer) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go s.handleSession(conn)
	}
}

func (s *SMTPServer) handleSession(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))

	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)

	writeLine := func(line string) error {
		if _, err := writer.WriteString(line + "\r\n"); err != nil {
			return err
		}
		return writer.Flush()
	}

	if err := writeLine("220 sentra.local ESMTP Sentra Mail Catcher"); err != nil {
		return
	}

	var mailFrom string
	var rcptTo []string
	inData := false
	authStage := ""
	var dataBuf bytes.Buffer

	for {
		rawLine, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line := strings.TrimRight(rawLine, "\r\n")

		if inData {
			if line == "." {
				inData = false
				s.persistCapturedMessage(mailFrom, rcptTo, dataBuf.Bytes())
				dataBuf.Reset()
				mailFrom = ""
				rcptTo = nil
				if writeErr := writeLine("250 2.0.0 Message accepted for local inspection"); writeErr != nil {
					return
				}
				continue
			}
			// Undo RFC 5321 dot-stuffing.
			if strings.HasPrefix(line, "..") {
				line = line[1:]
			}
			dataBuf.WriteString(line)
			dataBuf.WriteByte('\n')
			continue
		}

		if authStage != "" {
			if authStage == "username" {
				authStage = "password"
				if writeErr := writeLine("334 UGFzc3dvcmQ6"); writeErr != nil {
					return
				}
				continue
			}
			authStage = ""
			if writeErr := writeLine("235 2.7.0 Authentication successful"); writeErr != nil {
				return
			}
			continue
		}

		upper := strings.ToUpper(strings.TrimSpace(line))

		switch {
		case strings.HasPrefix(upper, "EHLO"):
			if err := writeLine("250-sentra.local"); err != nil {
				return
			}
			if err := writeLine("250-SIZE 26214400"); err != nil {
				return
			}
			if err := writeLine("250-8BITMIME"); err != nil {
				return
			}
			if err := writeLine("250 AUTH PLAIN LOGIN"); err != nil {
				return
			}

		case strings.HasPrefix(upper, "HELO"):
			if err := writeLine("250 sentra.local"); err != nil {
				return
			}

		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.Fields(line)
			if len(parts) >= 3 {
				if err := writeLine("235 2.7.0 Authentication successful"); err != nil {
					return
				}
			} else {
				authStage = "password"
				if err := writeLine("334 "); err != nil {
					return
				}
			}

		case strings.HasPrefix(upper, "AUTH LOGIN"):
			authStage = "username"
			if err := writeLine("334 VXNlcm5hbWU6"); err != nil {
				return
			}

		case strings.HasPrefix(upper, "MAIL FROM:"):
			mailFrom = extractAddressArg(line[len("MAIL FROM:"):])
			rcptTo = nil
			if err := writeLine("250 2.1.0 OK"); err != nil {
				return
			}

		case strings.HasPrefix(upper, "RCPT TO:"):
			addr := extractAddressArg(line[len("RCPT TO:"):])
			if addr != "" {
				rcptTo = append(rcptTo, addr)
			}
			if err := writeLine("250 2.1.5 OK"); err != nil {
				return
			}

		case upper == "DATA":
			inData = true
			dataBuf.Reset()
			if err := writeLine("354 End data with <CR><LF>.<CR><LF>"); err != nil {
				return
			}

		case upper == "RSET":
			mailFrom = ""
			rcptTo = nil
			dataBuf.Reset()
			if err := writeLine("250 2.0.0 OK"); err != nil {
				return
			}

		case upper == "NOOP":
			if err := writeLine("250 2.0.0 OK"); err != nil {
				return
			}

		case upper == "QUIT":
			_ = writeLine("221 2.0.0 Bye")
			return

		default:
			if err := writeLine("502 5.5.1 Command not implemented"); err != nil {
				return
			}
		}
	}
}

func (s *SMTPServer) persistCapturedMessage(envelopeFrom string, envelopeTo []string, rawPayload []byte) {
	sender := envelopeFrom
	recipient := strings.Join(envelopeTo, ", ")
	subject := "(No Subject)"
	rawHeaders := ""
	bodyText := string(rawPayload)

	if idx := bytes.Index(rawPayload, []byte("\n\n")); idx >= 0 {
		rawHeaders = strings.TrimSpace(string(rawPayload[:idx]))
	}

	if parsed, err := mail.ReadMessage(bytes.NewReader(rawPayload)); err == nil {
		if fromHdr := strings.TrimSpace(parsed.Header.Get("From")); fromHdr != "" {
			sender = decodeMIMEHeader(fromHdr)
		}
		if toHdr := strings.TrimSpace(parsed.Header.Get("To")); toHdr != "" {
			recipient = decodeMIMEHeader(toHdr)
		}
		if subjHdr := strings.TrimSpace(parsed.Header.Get("Subject")); subjHdr != "" {
			subject = decodeMIMEHeader(subjHdr)
		}

		var hdrLines []string
		for k, vals := range parsed.Header {
			for _, v := range vals {
				hdrLines = append(hdrLines, fmt.Sprintf("%s: %s", k, v))
			}
		}
		if len(hdrLines) > 0 {
			rawHeaders = strings.Join(hdrLines, "\n")
		}

		if extracted := extractReadableBody(textproto.MIMEHeader(parsed.Header), parsed.Body); extracted != "" {
			bodyText = extracted
		}
	}

	if sender == "" {
		sender = "unknown@localhost"
	}
	if recipient == "" {
		recipient = "recipient@localhost"
	}

	_, err := s.store.InsertEmail(store.Email{
		Sender:     sender,
		Recipient:  recipient,
		Subject:    subject,
		BodyText:   strings.TrimSpace(bodyText),
		RawHeaders: rawHeaders,
		ReceivedAt: time.Now().Format("2006-01-02 15:04:05"),
		IsRead:     false,
	})
	if err == nil {
		s.mu.Lock()
		cb := s.onReceive
		s.mu.Unlock()
		if cb != nil {
			cb()
		}
	}
}

func extractReadableBody(hdr textproto.MIMEHeader, body io.Reader) string {
	ct := hdr.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil {
		raw, _ := io.ReadAll(body)
		return decodeTransferEncoding(hdr.Get("Content-Transfer-Encoding"), raw)
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			raw, _ := io.ReadAll(body)
			return string(raw)
		}
		mr := multipart.NewReader(body, boundary)
		var plainFallback string
		var htmlFallback string

		for {
			part, partErr := mr.NextPart()
			if partErr != nil {
				break
			}
			partText := extractReadableBody(part.Header, part)
			partCT := strings.ToLower(part.Header.Get("Content-Type"))
			if strings.Contains(partCT, "text/plain") && plainFallback == "" {
				plainFallback = partText
			} else if htmlFallback == "" {
				htmlFallback = partText
			}
		}
		if plainFallback != "" {
			return plainFallback
		}
		return htmlFallback
	}

	raw, _ := io.ReadAll(body)
	return decodeTransferEncoding(hdr.Get("Content-Transfer-Encoding"), raw)
}

func decodeTransferEncoding(encoding string, raw []byte) string {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		cleaned := bytes.ReplaceAll(raw, []byte("\r"), nil)
		cleaned = bytes.ReplaceAll(cleaned, []byte("\n"), nil)
		if decoded, err := base64.StdEncoding.DecodeString(string(cleaned)); err == nil {
			return string(decoded)
		}
	case "quoted-printable":
		qp := quotedprintable.NewReader(bytes.NewReader(raw))
		if decoded, err := io.ReadAll(qp); err == nil {
			return string(decoded)
		}
	}
	return string(raw)
}

func decodeMIMEHeader(raw string) string {
	dec := new(mime.WordDecoder)
	if decoded, err := dec.DecodeHeader(raw); err == nil {
		return decoded
	}
	return raw
}

func extractAddressArg(arg string) string {
	trimmed := strings.TrimSpace(arg)
	if start := strings.IndexByte(trimmed, '<'); start >= 0 {
		if end := strings.IndexByte(trimmed[start:], '>'); end > 0 {
			return strings.TrimSpace(trimmed[start+1 : start+end])
		}
	}
	if spaceIdx := strings.IndexByte(trimmed, ' '); spaceIdx > 0 {
		trimmed = trimmed[:spaceIdx]
	}
	return strings.Trim(trimmed, "<> ")
}