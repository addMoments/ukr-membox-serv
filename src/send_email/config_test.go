package sendemail

import (
	"strings"
	"testing"
)

func TestSeparateSenderAndImapFallBackToSmtpAccount(t *testing.T) {
	old := &Mail_serv{Outgoing_server: "mail.example.ua", Username: "noreply@example.ua", Password: "p"}
	if old.from_address() != "noreply@example.ua" || old.imap_server() != "mail.example.ua" ||
		old.imap_username() != "noreply@example.ua" || old.imap_password() != "p" {
		t.Fatalf("fallbacks changed the old config: %q %q %q", old.from_address(), old.imap_server(), old.imap_username())
	}

	resend := &Mail_serv{
		Outgoing_server: "smtp.resend.com", Smtp_port: 465, Username: "resend", Password: "re_x",
		Display_name: "Add Moments", From_address: "noreply@example.ua",
		Imap_server: "mail.example.ua", Imap_username: "noreply@example.ua", Imap_password: "p",
	}
	if resend.imap_server() != "mail.example.ua" || resend.imap_username() != "noreply@example.ua" || resend.imap_password() != "p" {
		t.Fatal("imap settings not used")
	}
	if resend.sender_domain() != "example.ua" {
		t.Fatalf("sender domain %q", resend.sender_domain())
	}
	raw := string(resend.build_message([]string{"a@b.c"}, "s", []byte("<p>x</p>"), nil, resend.new_message_ids()))
	if !strings.Contains(raw, "From: Add Moments <noreply@example.ua>") || strings.Contains(raw, "<resend>") {
		t.Fatalf("From header wrong:\n%s", raw[:300])
	}
}
