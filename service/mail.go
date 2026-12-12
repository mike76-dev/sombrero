package service

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// Message is a plain-text mail to one recipient.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Mailer sends the service's mails.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// How long a mail may take to go out.
const mailTimeout = 30 * time.Second

// NewMailer returns the mailer the config asks for: SMTP where a host is named,
// the log otherwise.
func NewMailer(cfg stores.MailConfig) Mailer {
	if cfg.Host == "" {
		return LogMailer{}
	}
	return &SMTPMailer{cfg: cfg}
}

// LogMailer writes the mails to the log instead of sending them.
type LogMailer struct{}

// Send implements Mailer.
func (LogMailer) Send(_ context.Context, m Message) error {
	log.Printf("Mail to %s (no mail server is configured, so it goes no further)\nSubject: %s\n\n%s", m.To, m.Subject, m.Body)
	return nil
}

// SMTPMailer sends over SMTP with a password, through TLS from the start on
// port 465 and after STARTTLS on every other port.
type SMTPMailer struct {
	cfg stores.MailConfig
}

// Send implements Mailer. The message goes out in the background, so that the
// answer to a signup or a reset does not tell how long the mail server took,
// or whether a mail was sent at all; a failure is logged.
func (s *SMTPMailer) Send(_ context.Context, m Message) error {
	go func() {
		if err := s.send(context.Background(), m); err != nil {
			log.Printf("Mail to %s (%s): %v", m.To, m.Subject, err)
		}
	}()
	return nil
}

// send delivers the message over SMTP within the mail timeout.
func (s *SMTPMailer) send(ctx context.Context, m Message) error {
	port := s.cfg.Port
	if port == 0 {
		port = stores.DefaultMailPort
	}
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(port))
	ctx, cancel := context.WithTimeout(ctx, mailTimeout)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to reach the mail server: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	tlsConfig := &tls.Config{ServerName: s.cfg.Host}
	if port == 465 {
		conn = tls.Client(conn, tlsConfig)
	}
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("the mail server did not greet: %w", err)
	}
	defer c.Close()

	if port != 465 {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("the mail server offers no STARTTLS")
		}
		if err := c.StartTLS(tlsConfig); err != nil {
			return fmt.Errorf("failed to start TLS with the mail server: %w", err)
		}
	}
	if s.cfg.User != "" {
		if err := c.Auth(smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)); err != nil {
			return fmt.Errorf("the mail server refused the login: %w", err)
		}
	}
	if err := c.Mail(s.cfg.From); err != nil {
		return fmt.Errorf("the mail server refused the sender: %w", err)
	}
	if err := c.Rcpt(m.To); err != nil {
		return fmt.Errorf("the mail server refused the recipient: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("the mail server refused the message: %w", err)
	}
	if _, err := w.Write([]byte(s.render(m))); err != nil {
		return fmt.Errorf("failed to send the message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("the mail server did not take the message: %w", err)
	}
	return c.Quit()
}

// render is the message as it goes over the wire: the headers, then the body
// with its line ends as SMTP wants them.
func (s *SMTPMailer) render(m Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", s.cfg.From)
	fmt.Fprintf(&b, "To: %s\r\n", m.To)
	fmt.Fprintf(&b, "Subject: %s\r\n", strings.ReplaceAll(strings.ReplaceAll(m.Subject, "\r", " "), "\n", " "))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
	body := strings.ReplaceAll(m.Body, "\r\n", "\n")
	for _, line := range strings.Split(body, "\n") {
		// A line of one dot would end the message early.
		if strings.HasPrefix(line, ".") {
			line = "." + line
		}
		b.WriteString(line + "\r\n")
	}
	return b.String()
}
