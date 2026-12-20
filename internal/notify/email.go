// Package notify provides notification backends for Dockhand.
package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// defaultSMTPTimeout bounds SMTP dialing and I/O when the context has no deadline.
const defaultSMTPTimeout = 10 * time.Second

// sendMailHook allows tests to override SMTP sending behavior. When nil, the
// notifier dials the SMTP server itself so that the context can cancel the send.
var sendMailHook func(addr string, a smtp.Auth, from string, to []string, msg []byte) error

// Email sends notifications via SMTP.
type Email struct {
	Host, User, Pass string
	Port             int
	To               []string
}

// Name returns the notifier backend name.
func (e *Email) Name() string {
	_ = e
	return "Email"
}

// Send sends an email with the provided title and message via SMTP.
func (e *Email) Send(ctx context.Context, title, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	from := e.User
	if from == "" {
		from = "noreply@" + e.Host
	}
	addr := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
	var auth smtp.Auth
	if e.User != "" {
		auth = smtp.PlainAuth("", e.User, e.Pass, e.Host)
	}
	msg := e.buildMessage(from, title, message)
	if sendMailHook != nil {
		return sendMailHook(addr, auth, from, e.To, msg)
	}
	return sendMailContext(ctx, addr, auth, from, e.To, msg)
}

// buildMessage renders a minimal RFC 5322 text/plain message.
func (e *Email) buildMessage(from, title, message string) []byte {
	subject := mime.QEncoding.Encode("utf-8", "[Dockhand] "+sanitizeHeaderValue(title))
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", sanitizeHeaderValue(from))
	fmt.Fprintf(&b, "To: %s\r\n", sanitizeHeaderValue(strings.Join(e.To, ", ")))
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("\r\n")
	b.WriteString(message)
	return []byte(b.String())
}

// sanitizeHeaderValue removes CR/LF so user-supplied text cannot inject headers.
func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// sendMailContext performs the SMTP conversation with deadlines derived from
// the context (or defaultSMTPTimeout when it has none).
func sendMailContext(ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	deadline := time.Now().Add(defaultSMTPTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	dialer := &net.Dialer{Timeout: time.Until(deadline)}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// Wake pending I/O as soon as the context is cancelled, even if the
	// context deadline is later than the connection deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return contextError(ctx, err)
	}
	defer func() { _ = c.Close() }()

	if ok, _ := c.Extension("STARTTLS"); ok {
		// TLS 1.2 is the floor; many SMTP relays still do not offer 1.3.
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return contextError(ctx, err)
		}
	}
	if auth != nil {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("smtp: server doesn't support AUTH")
		}
		if err := c.Auth(auth); err != nil {
			return contextError(ctx, err)
		}
	}
	if err := c.Mail(from); err != nil {
		return contextError(ctx, err)
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return contextError(ctx, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return contextError(ctx, err)
	}
	if _, err := w.Write(msg); err != nil {
		_ = w.Close()
		return contextError(ctx, err)
	}
	if err := w.Close(); err != nil {
		return contextError(ctx, err)
	}
	if err := c.Quit(); err != nil {
		return contextError(ctx, err)
	}
	return nil
}

// contextError prefers the context error when I/O failed because the context ended.
func contextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// The connection deadline is derived from the context deadline, but the
	// context's timer may not have fired yet when the I/O times out.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
	}
	return err
}
