// Package mail renders and delivers email. The transport is chosen by
// configuration: SMTP for real delivery, or the log, so a developer can read
// one-time codes without a mail account.
package mail

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"seatswift/internal/config"
)

type Message struct {
	To      string
	Subject string
	HTML    string
}

type Sender interface {
	Send(ctx context.Context, m Message) error
}

func NewSender(cfg config.Mail, log *slog.Logger) Sender {
	if cfg.Transport == config.MailSMTP {
		return &smtpSender{cfg: cfg}
	}
	return &logSender{log: log}
}

//go:embed templates/*.html
var templateFiles embed.FS

// html/template escapes by context, so a movie title can't inject markup.
var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"rupees": func(paise int) string { return fmt.Sprintf("₹%d.%02d", paise/100, paise%100) },
	"upper":  strings.ToUpper,
	"join":   func(items []string) string { return strings.Join(items, ", ") },
}).ParseFS(templateFiles, "templates/*.html"))

// Render builds a message from a template. Newlines are stripped from the
// subject, because a header must never be able to start another header.
func Render(to, subject, name string, data any) (Message, error) {
	var html bytes.Buffer
	if err := templates.ExecuteTemplate(&html, name+".html", data); err != nil {
		return Message{}, fmt.Errorf("render %s email: %w", name, err)
	}
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	return Message{To: to, Subject: subject, HTML: html.String()}, nil
}

// OTP builds the one-time code email.
func OTP(to, code, purpose string, ttl time.Duration) (Message, error) {
	return Render(to, "Your SeatSwift OTP Code", "otp", map[string]any{
		"Code": code, "Purpose": purpose, "Minutes": int(ttl.Minutes()),
	})
}

type logSender struct{ log *slog.Logger }

var (
	styleBlocks = regexp.MustCompile(`(?s)<style.*?</style>`)
	tags        = regexp.MustCompile(`<[^>]+>`)
)

func (s *logSender) Send(ctx context.Context, m Message) error {
	text := tags.ReplaceAllString(styleBlocks.ReplaceAllString(m.HTML, ""), " ")
	s.log.InfoContext(ctx, "email (log transport)", "to", m.To, "subject", m.Subject,
		"preview", strings.Join(strings.Fields(text), " "))
	return nil
}

type smtpSender struct{ cfg config.Mail }

func (s *smtpSender) Send(ctx context.Context, m Message) error {
	raw := s.format(m)

	// net/smtp knows nothing about contexts, so the deadline goes on the socket.
	dialer := net.Dialer{Timeout: 10 * time.Second}
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(20 * time.Second)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}

	client, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer client.Close()

	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(tlsConfig(s.cfg.Host, s.cfg.AllowTLS12)); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if s.cfg.User != "" {
		// PlainAuth refuses to send a password over an unencrypted connection.
		if err := client.Auth(smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := client.Mail(s.cfg.FromEmail); err != nil {
		return fmt.Errorf("smtp from: %w", err)
	}
	if err := client.Rcpt(m.To); err != nil {
		return fmt.Errorf("smtp recipient: %w", err)
	}
	body, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := body.Write(raw); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := body.Close(); err != nil {
		return fmt.Errorf("smtp not accepted: %w", err)
	}
	// Accepted above, so a failed QUIT must not make the caller send it again.
	_ = client.Quit()
	return nil
}

func (s *smtpSender) format(m Message) []byte {
	from := mail.Address{Name: s.cfg.FromName, Address: s.cfg.FromEmail}
	to := mail.Address{Address: m.To}

	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\n",
		from.String(), to.String(), mime.QEncoding.Encode("utf-8", m.Subject), time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")

	encoded := base64.StdEncoding.EncodeToString([]byte(m.HTML))
	for len(encoded) > 76 {
		b.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded + "\r\n")
	return b.Bytes()
}

// Outbox is an in-memory sender for tests.
type Outbox struct {
	mu   sync.Mutex
	sent []Message
	// Fail, when set, decides whether a delivery fails.
	Fail func(Message) error
}

func (o *Outbox) Send(_ context.Context, m Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Fail != nil {
		if err := o.Fail(m); err != nil {
			return err
		}
	}
	o.sent = append(o.sent, m)
	return nil
}

func (o *Outbox) Sent() []Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Message(nil), o.sent...)
}
