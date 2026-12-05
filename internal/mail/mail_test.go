package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"

	"seatswift/internal/config"
)

// fakeSMTP accepts one message and returns what it was sent.
func fakeSMTP(t *testing.T) (port int, received <-chan string) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	messages := make(chan string, 1)

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		in := bufio.NewReader(conn)
		say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
		say("220 fake ready")
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				return
			}
			switch verb := strings.ToUpper(strings.Fields(line + " x")[0]); verb {
			case "DATA":
				say("354 go on")
				var message strings.Builder
				for {
					line, err := in.ReadString('\n')
					if err != nil || line == ".\r\n" {
						break
					}
					message.WriteString(line)
				}
				messages <- message.String()
				say("250 accepted")
			case "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port, messages
}

func TestSMTPDelivery(t *testing.T) {
	port, received := fakeSMTP(t)
	sender := NewSender(config.Mail{
		Transport: config.MailSMTP, Host: "127.0.0.1", Port: port, FromName: "SeatSwift", FromEmail: "noreply@example.test",
	}, slog.New(slog.DiscardHandler))

	html := "<p>₹420.00 " + strings.Repeat("long line ", 50) + "</p>"
	if err := sender.Send(t.Context(), Message{To: "a@example.test", Subject: "Booking – ₹", HTML: html}); err != nil {
		t.Fatal(err)
	}

	parsed, err := mail.ReadMessage(strings.NewReader(<-received))
	if err != nil {
		t.Fatal(err)
	}
	if to := parsed.Header.Get("To"); to != "<a@example.test>" {
		t.Errorf("To = %q", to)
	}
	body, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, parsed.Body))
	if err != nil || string(body) != html {
		t.Errorf("the body did not survive the trip: %v", err)
	}
}

func TestSMTPGivesUpOnASilentServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0") // Accepts, and says nothing.
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sender := NewSender(config.Mail{
		Transport: config.MailSMTP, Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
	}, slog.New(slog.DiscardHandler))

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := sender.Send(ctx, Message{To: "a@example.test"}); err == nil {
		t.Error("want an error")
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("waited %s", took)
	}
}
