package notify

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEmailSubjectSanitization(t *testing.T) {
	var sentMsg []byte
	old := sendMailHook
	sendMailHook = func(addr string, a smtp.Auth, from string, to []string, msg []byte) error {
		sentMsg = msg
		return nil
	}
	t.Cleanup(func() { sendMailHook = old })

	e := &Email{Host: "mail.test", Port: 25, User: "u", To: []string{"a@b"}}
	if err := e.Send(context.Background(), "Hello\r\nBcc: evil@example.com", "body"); err != nil {
		t.Fatalf("email send failed: %v", err)
	}
	msg := string(sentMsg)
	if strings.Contains(msg, "\r\nBcc:") || strings.Contains(msg, "\nBcc:") {
		t.Fatalf("subject allowed header injection: %q", msg)
	}
	if !strings.Contains(msg, "Subject: [Dockhand] Hello") {
		t.Fatalf("expected sanitized subject, got %q", msg)
	}
}

func TestEmailNonASCIISubjectIsEncoded(t *testing.T) {
	var sentMsg []byte
	old := sendMailHook
	sendMailHook = func(addr string, a smtp.Auth, from string, to []string, msg []byte) error {
		sentMsg = msg
		return nil
	}
	t.Cleanup(func() { sendMailHook = old })

	e := &Email{Host: "mail.test", Port: 25, User: "u", To: []string{"a@b"}}
	if err := e.Send(context.Background(), "Héllo", "body"); err != nil {
		t.Fatalf("email send failed: %v", err)
	}
	want := "Subject: " + mime.QEncoding.Encode("utf-8", "[Dockhand] Héllo") + "\r\n"
	if !strings.Contains(string(sentMsg), want) {
		t.Fatalf("expected RFC 2047 encoded subject %q, got %q", want, sentMsg)
	}
}

func TestEmailSendHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &Email{Host: "mail.invalid", Port: 25, To: []string{"a@b"}}
	if err := e.Send(ctx, "T", "M"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestEmailSendHonorsContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		// Read whatever the client sends but never answer, simulating a stalled server.
		_, _ = io.Copy(io.Discard, conn)
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split addr failed: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("bad port: %v", err)
	}

	e := &Email{Host: host, Port: port, User: "u", To: []string{"a@b"}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = e.Send(ctx, "T", "M")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("send did not honor the context deadline, took %v", elapsed)
	}
}
