package mail

import (
	"bytes"
	"encoding/json"
	"io"
	netmail "net/mail"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

func TestReadBodyDecodesMultipartQuotedPrintable(t *testing.T) {
	raw := strings.Join([]string{
		`Content-Type: multipart/alternative; boundary="part-boundary"`,
		"",
		"--part-boundary",
		`Content-Type: text/plain; charset=UTF-8`,
		`Content-Transfer-Encoding: quoted-printable`,
		"",
		"=E6=AC=A2=E8=BF=8E=E4=BD=BF=E7=94=A8 iCloud =E9=82=AE=E4=BB=B6",
		"--part-boundary",
		`Content-Type: text/html; charset=UTF-8`,
		"",
		"<p>fallback</p>",
		"--part-boundary--",
	}, "\r\n")

	msg, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}

	body, err := readBody(msg)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if body != "欢迎使用 iCloud 邮件" {
		t.Fatalf("unexpected body %q", body)
	}
}

func TestReadBodyFallsBackToHTMLText(t *testing.T) {
	raw := strings.Join([]string{
		`Content-Type: multipart/alternative; boundary="part-boundary"`,
		"",
		"--part-boundary",
		`Content-Type: text/html; charset=UTF-8`,
		`Content-Transfer-Encoding: base64`,
		"",
		"PHA+5L2g5aW9Jm5ic3A7PC9wPg==",
		"--part-boundary--",
	}, "\r\n")

	msg, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}

	body, err := readBody(msg)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if body != "你好" {
		t.Fatalf("unexpected body %q", body)
	}
}

func TestStripHTMLDropsStyleAndScriptContent(t *testing.T) {
	raw := strings.Join([]string{
		"<html>",
		"<head>",
		"<style>",
		"@font-face {",
		"font-family: Söhne;",
		"}",
		".ExternalClass td { line-height: 100%; }",
		"</style>",
		"<script>window.noise = true;</script>",
		"</head>",
		"<body>",
		"<h1>你的 ChatGPT 临时验证码</h1>",
		"<p>123456</p>",
		"</body>",
		"</html>",
	}, "\n")

	body := stripHTML(raw)

	if strings.Contains(body, "@font-face") || strings.Contains(body, ".ExternalClass") {
		t.Fatalf("style content leaked into body: %q", body)
	}
	if body != "你的 ChatGPT 临时验证码\n\n123456" {
		t.Fatalf("unexpected body %q", body)
	}
}

func TestFolderRoleDetectsJunkSpecialUse(t *testing.T) {
	if got := folderRole("Whatever", []string{imap.JunkAttr}); got != "junk" {
		t.Fatalf("expected junk role, got %q", got)
	}
}

func TestMessageMatchesAliasFromRawHeaders(t *testing.T) {
	message := Message{
		To:    "隐藏邮件地址",
		match: "X-Original-To: gratins.burners1e@icloud.com",
	}

	if !message.matches("gratins.burners1e@icloud.com") {
		t.Fatal("expected alias to match raw header text")
	}
}

func TestPickupRequiresExactRecipientHeader(t *testing.T) {
	const alias = "alias@icloud.com"
	for _, test := range []struct {
		header netmail.Header
		want   bool
	}{
		{netmail.Header{"To": {"Other <other@icloud.com>"}, "X-Original-To": {"ALIAS@icloud.com"}}, true},
		{netmail.Header{"To": {"alias@icloud.com.example"}}, false},
		{netmail.Header{"To": {"other@icloud.com"}, "From": {alias}, "Subject": {alias}}, false},
		{netmail.Header{"X-Icloud-Hme": {"p=ALIAS@icloud.com; other metadata"}}, true},
		{netmail.Header{"X-Icloud-Hme": {"p=alias@icloud.com.example; " + alias}}, false},
	} {
		if got := pickupRecipientMatches(test.header, alias); got != test.want {
			t.Errorf("recipient check returned %v, want %v for %v", got, test.want, test.header)
		}
	}
}

func TestToMessageSummaryDoesNotReadFetchedBody(t *testing.T) {
	section := &imap.BodySectionName{}
	msg := &imap.Message{
		Uid: 42,
		Envelope: &imap.Envelope{
			Subject: "One time code",
			Date:    time.Date(2026, 8, 13, 9, 30, 0, 0, time.UTC),
			From:    []*imap.Address{{PersonalName: "Service", MailboxName: "noreply", HostName: "example.com"}},
			To:      []*imap.Address{{MailboxName: "alias", HostName: "icloud.com"}},
		},
		Body: map[*imap.BodySectionName]imap.Literal{
			section: bytes.NewBufferString("Content-Type: text/plain\r\n\r\nCode 123456"),
		},
	}

	summary := toMessageSummary(msg, "INBOX")

	if summary.Preview != "" {
		t.Fatalf("expected summary preview to stay empty, got %q", summary.Preview)
	}
	if summary.match != "" {
		t.Fatalf("expected summary match text to stay empty, got %q", summary.match)
	}
	body := msg.GetBody(section)
	if body == nil {
		t.Fatal("test setup should include a body literal")
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read body literal: %v", err)
	}
	if !strings.Contains(string(raw), "Code 123456") {
		t.Fatalf("expected body literal to remain unread, got %q", string(raw))
	}
}

func TestReadBodyPartsMultipartAlternativeExtractsHTMLAndMagicLinks(t *testing.T) {
	raw := strings.Join([]string{
		`Content-Type: multipart/mixed; boundary="outer-boundary"`,
		"",
		"--outer-boundary",
		`Content-Type: multipart/alternative; boundary="alt-boundary"`,
		"",
		"--alt-boundary",
		`Content-Type: text/plain; charset=UTF-8`,
		"",
		"Sign in to Sakana AI",
		"Visit https://sakana.ai/help.",
		"--alt-boundary",
		`Content-Type: multipart/related; boundary="rel-boundary"`,
		"",
		"--rel-boundary",
		`Content-Type: text/html; charset=UTF-8`,
		`Content-Transfer-Encoding: quoted-printable`,
		"",
		`<html><body><p>Click below:</p><a href=3D"https://auth.sakana.ai/__/auth/action?mode=3DsignIn&amp;oobCode=3Dabc123">Sign in to Sakana AI</a><a href=3D"https://auth.sakana.ai/__/auth/action?mode=3DsignIn&amp;oobCode=3Dabc123">Duplicate</a><a href=3D"mailto:support@sakana.ai">Mail</a></body></html>`,
		"--rel-boundary--",
		"--alt-boundary--",
		"--outer-boundary",
		`Content-Type: text/html; charset=UTF-8`,
		`Content-Disposition: attachment; filename="ignored.html"`,
		"",
		`<a href="https://ignored.example.com/attachment">Ignored</a>`,
		"--outer-boundary--",
	}, "\r\n")

	msg, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}

	parts, err := readBodyParts(msg)
	if err != nil {
		t.Fatalf("readBodyParts: %v", err)
	}

	wantText := "Sign in to Sakana AI\r\nVisit https://sakana.ai/help."
	if parts.Text != wantText {
		t.Fatalf("unexpected text: got %q, want %q", parts.Text, wantText)
	}
	if !strings.Contains(parts.HTML, `href="https://auth.sakana.ai/__/auth/action?mode=signIn&amp;oobCode=abc123"`) {
		t.Fatalf("expected decoded HTML to contain anchor href, got %q", parts.HTML)
	}
	wantLinks := []string{
		"https://auth.sakana.ai/__/auth/action?mode=signIn&oobCode=abc123",
		"https://sakana.ai/help",
	}
	if !reflect.DeepEqual(parts.Links, wantLinks) {
		t.Fatalf("unexpected links:\ngot:  %#v\nwant: %#v", parts.Links, wantLinks)
	}
}

func TestReadBodyPartsPureHTMLMagicLink(t *testing.T) {
	raw := strings.Join([]string{
		`Content-Type: text/html; charset=UTF-8`,
		"",
		`<html><body><p>Confirm your login:</p><p><a href="https://claude.ai/magic-link?token=xyz&amp;next=%2Fchat">Sign in to Claude</a></p></body></html>`,
	}, "\r\n")

	msg, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}

	parts, err := readBodyParts(msg)
	if err != nil {
		t.Fatalf("readBodyParts: %v", err)
	}

	if parts.Text != "Confirm your login:\nSign in to Claude" {
		t.Fatalf("unexpected fallback text: %q", parts.Text)
	}
	if !strings.Contains(parts.HTML, "https://claude.ai/magic-link") {
		t.Fatalf("expected raw HTML preserved, got %q", parts.HTML)
	}
	wantLinks := []string{"https://claude.ai/magic-link?token=xyz&next=%2Fchat"}
	if !reflect.DeepEqual(parts.Links, wantLinks) {
		t.Fatalf("unexpected links: got %#v, want %#v", parts.Links, wantLinks)
	}
}

func TestToMessageWithBodyPopulatesHTMLAndLinks(t *testing.T) {
	rawMail := strings.Join([]string{
		`From: Sakana AI <noreply@sakana.ai>`,
		`To: alias@icloud.com`,
		`Subject: Sign in to Sakana AI`,
		`Content-Type: multipart/alternative; boundary="b1"`,
		"",
		"--b1",
		`Content-Type: text/plain; charset=UTF-8`,
		"",
		"Sign in to Sakana AI",
		"--b1",
		`Content-Type: text/html; charset=UTF-8`,
		"",
		`<a href="https://sakana.example/login?mode=signIn&amp;oobCode=tok1">Sign in to Sakana AI</a>`,
		"--b1--",
	}, "\r\n")

	section := &imap.BodySectionName{}
	imapMsg := &imap.Message{
		Uid: 6833,
		Envelope: &imap.Envelope{
			Subject: "Sign in to Sakana AI",
			Date:    time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC),
			From:    []*imap.Address{{MailboxName: "noreply", HostName: "sakana.ai"}},
			To:      []*imap.Address{{MailboxName: "alias", HostName: "icloud.com"}},
		},
		Body: map[*imap.BodySectionName]imap.Literal{
			section: bytes.NewBufferString(rawMail),
		},
	}

	got := toMessageWithBody(imapMsg, "INBOX")
	if got.Preview != "Sign in to Sakana AI" {
		t.Fatalf("unexpected preview: %q", got.Preview)
	}
	if !strings.Contains(got.HTML, "oobCode=tok1") {
		t.Fatalf("expected HTML to be populated, got %q", got.HTML)
	}
	wantLinks := []string{"https://sakana.example/login?mode=signIn&oobCode=tok1"}
	if !reflect.DeepEqual(got.Links, wantLinks) {
		t.Fatalf("unexpected links: got %#v, want %#v", got.Links, wantLinks)
	}

	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal message: %v", err)
	}
	if _, ok := payload["html"]; !ok {
		t.Fatalf("expected json to include html field: %s", encoded)
	}
	if _, ok := payload["links"]; !ok {
		t.Fatalf("expected json to include links field: %s", encoded)
	}
}

func TestFetchPickupPopulatesHTMLAndLinks(t *testing.T) {
	rawMail := strings.Join([]string{
		`From: Sakana AI <noreply@sakana.ai>`,
		`To: alias@icloud.com`,
		`Subject: Sign in to Sakana AI`,
		`Content-Type: multipart/alternative; boundary="b2"`,
		"",
		"--b2",
		`Content-Type: text/plain; charset=UTF-8`,
		"",
		"Sign in to Sakana AI",
		"--b2",
		`Content-Type: text/html; charset=UTF-8`,
		"",
		`<a href="https://sakana.example/auth?mode=signIn&amp;oobCode=pickup99">Sign in</a>`,
		"--b2--",
	}, "\r\n")

	c := &Client{}
	seqset := new(imap.SeqSet)
	seqset.AddNum(6833)
	since := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	messages, err := c.fetchPickup(func(_ *imap.SeqSet, _ []imap.FetchItem, ch chan *imap.Message) error {
		defer close(ch)
		sec := &imap.BodySectionName{}
		ch <- &imap.Message{
			Uid:          6833,
			InternalDate: time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC),
			Envelope: &imap.Envelope{
				Subject: "Sign in to Sakana AI",
				Date:    time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC),
				From:    []*imap.Address{{MailboxName: "noreply", HostName: "sakana.ai"}},
				To:      []*imap.Address{{MailboxName: "alias", HostName: "icloud.com"}},
			},
			Body: map[*imap.BodySectionName]imap.Literal{
				sec: bytes.NewBufferString(rawMail),
			},
		}
		return nil
	}, seqset, "INBOX", "alias@icloud.com", since, true)
	if err != nil {
		t.Fatalf("fetchPickup: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(messages))
	}
	if messages[0].Preview != "Sign in to Sakana AI" {
		t.Fatalf("unexpected preview: %q", messages[0].Preview)
	}
	if !strings.Contains(messages[0].HTML, "oobCode=pickup99") {
		t.Fatalf("expected HTML populated, got %q", messages[0].HTML)
	}
	wantLinks := []string{"https://sakana.example/auth?mode=signIn&oobCode=pickup99"}
	if !reflect.DeepEqual(messages[0].Links, wantLinks) {
		t.Fatalf("unexpected links: got %#v, want %#v", messages[0].Links, wantLinks)
	}
}
