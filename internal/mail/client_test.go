package mail

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	netmail "net/mail"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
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

func TestFindByRecipientSingleORSearchAndEmptyFolderEarlyExit(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()

	var mu sync.Mutex
	var commands []string
	go func() {
		defer remote.Close()
		fmt.Fprint(remote, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		scanner := bufio.NewScanner(remote)
		currentFolder := ""
		for scanner.Scan() {
			line := scanner.Text()
			mu.Lock()
			commands = append(commands, line)
			mu.Unlock()
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[1] {
			case "EXAMINE":
				if strings.Contains(strings.ToUpper(line), "JUNK") {
					currentFolder = "Junk"
					fmt.Fprintf(remote, "* 0 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
				} else {
					currentFolder = "INBOX"
					fmt.Fprintf(remote, "* 5 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
				}
			case "UID":
				if fields[2] == "SEARCH" {
					if currentFolder == "INBOX" {
						// 故意乱序返回 3 个 UID，验证排序后只拉取最新 limit=2 条
						fmt.Fprintf(remote, "* SEARCH 30 10 20\r\n%s OK searched\r\n", fields[0])
					} else {
						fmt.Fprintf(remote, "* SEARCH\r\n%s OK searched\r\n", fields[0])
					}
					continue
				}
				if fields[2] == "FETCH" {
					now := time.Now().UTC().Format(time.RFC1123Z)
					for idx, uid := range []int{20, 30} {
						fmt.Fprintf(remote, "* %d FETCH (UID %d FLAGS () ENVELOPE (\"%s\" \"Subj %d\" ((NIL NIL \"noreply\" \"example.com\")) NIL NIL ((NIL NIL \"alias\" \"icloud.com\")) NIL NIL NIL NIL))\r\n",
							idx+1, uid, now, uid)
					}
					fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
				}
			default:
				fmt.Fprintf(remote, "%s OK done\r\n", fields[0])
			}
		}
	}()

	cli, err := imapclient.New(local)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{cli: cli}
	msgs, err := c.FindByRecipientInFolder("alias@icloud.com", "all", 2, 7)
	if err != nil {
		t.Fatalf("FindByRecipientInFolder: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	mu.Lock()
	defer mu.Unlock()
	searchCount := 0
	for _, cmd := range commands {
		if strings.Contains(cmd, "UID SEARCH") {
			searchCount++
			if !strings.Contains(cmd, "OR") || !strings.Contains(strings.ToLower(cmd), strings.ToLower(applePickupHeader)) {
				t.Fatalf("expected single compound OR search with %s, got: %s", applePickupHeader, cmd)
			}
		}
		if strings.Contains(cmd, "UID FETCH") {
			if strings.Contains(cmd, "10") {
				t.Fatalf("expected oldest UID 10 to be trimmed after sorting, got: %s", cmd)
			}
			if strings.Contains(cmd, "BODY.PEEK[]") {
				t.Fatalf("includeBody=false must not request full BODY.PEEK[]: %s", cmd)
			}
		}
	}
	if searchCount != 1 {
		t.Fatalf("expected exactly 1 UID SEARCH (empty Junk must exit early), got %d: %v", searchCount, commands)
	}
}

func TestFindByRecipientFallbackHeaderFirstOnlyFetchesMatchedBodies(t *testing.T) {
	for _, includeBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("includeBody=%v", includeBody), func(t *testing.T) {
			local, remote := net.Pipe()
			defer local.Close()

			var mu sync.Mutex
			var commands []string
			go func() {
				defer remote.Close()
				fmt.Fprint(remote, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
				scanner := bufio.NewScanner(remote)
				now := time.Now().UTC().Format(time.RFC1123Z)
				for scanner.Scan() {
					line := scanner.Text()
					mu.Lock()
					commands = append(commands, line)
					mu.Unlock()
					fields := strings.Fields(line)
					if len(fields) < 2 {
						continue
					}
					switch fields[1] {
					case "EXAMINE":
						fmt.Fprintf(remote, "* 3 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
					case "UID":
						if fields[2] == "SEARCH" {
							if strings.Contains(line, "OR") {
								// 首次收件人搜索未命中，触发兜底
								fmt.Fprintf(remote, "* SEARCH\r\n%s OK searched\r\n", fields[0])
							} else {
								// SINCE 搜索返回 2 条近期候选 UID
								fmt.Fprintf(remote, "* SEARCH 101 102\r\n%s OK searched\r\n", fields[0])
							}
							continue
						}
						if fields[2] == "FETCH" {
							if strings.Contains(line, "HEADER.FIELDS") {
								hdr1 := "To: other@icloud.com\r\n\r\n"
								hdr2 := "To: hidden@icloud.com\r\nX-Original-To: alias@icloud.com\r\n\r\n"
								fmt.Fprintf(remote, "* 1 FETCH (UID 101 FLAGS () ENVELOPE (\"%s\" \"Unrelated\" ((NIL NIL \"a\" \"b.com\")) NIL NIL ((NIL NIL \"other\" \"icloud.com\")) NIL NIL NIL NIL) BODY[HEADER.FIELDS (To Cc Delivered-To X-Original-To Envelope-To X-Forwarded-To X-Apple-HME X-iCloud-HME)] {%d}\r\n%s)\r\n", now, len(hdr1), hdr1)
								fmt.Fprintf(remote, "* 2 FETCH (UID 102 FLAGS () ENVELOPE (\"%s\" \"Your Code\" ((NIL NIL \"a\" \"b.com\")) NIL NIL ((NIL NIL \"hidden\" \"icloud.com\")) NIL NIL NIL NIL) BODY[HEADER.FIELDS (To Cc Delivered-To X-Original-To Envelope-To X-Forwarded-To X-Apple-HME X-iCloud-HME)] {%d}\r\n%s)\r\n", now, len(hdr2), hdr2)
								fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
							} else {
								raw := "From: a@b.com\r\nTo: hidden@icloud.com\r\nX-Original-To: alias@icloud.com\r\nContent-Type: text/plain\r\n\r\nOTP 654321"
								fmt.Fprintf(remote, "* 2 FETCH (UID 102 FLAGS () ENVELOPE (\"%s\" \"Your Code\" ((NIL NIL \"a\" \"b.com\")) NIL NIL ((NIL NIL \"hidden\" \"icloud.com\")) NIL NIL NIL NIL) BODY[] {%d}\r\n%s)\r\n", now, len(raw), raw)
								fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
							}
						}
					default:
						fmt.Fprintf(remote, "%s OK done\r\n", fields[0])
					}
				}
			}()

			cli, err := imapclient.New(local)
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{cli: cli}
			var msgs []Message
			if includeBody {
				msgs, err = c.FindByRecipientInFolderWithBodies("alias@icloud.com", "inbox", 5, 3)
			} else {
				msgs, err = c.FindByRecipientInFolder("alias@icloud.com", "inbox", 5, 3)
			}
			if err != nil {
				t.Fatalf("FindByRecipientInFolder: %v", err)
			}
			if len(msgs) != 1 || msgs[0].UID != "102" {
				t.Fatalf("expected only UID 102, got %+v", msgs)
			}
			if includeBody && msgs[0].Preview != "OTP 654321" {
				t.Fatalf("expected body text when includeBody=true, got %q", msgs[0].Preview)
			}
			if !includeBody && msgs[0].Preview != "" {
				t.Fatalf("expected empty preview when includeBody=false, got %q", msgs[0].Preview)
			}

			mu.Lock()
			defer mu.Unlock()
			examineCount := 0
			fullBodyFetches := 0
			for _, cmd := range commands {
				if strings.Contains(cmd, "EXAMINE") {
					examineCount++
				}
				if strings.Contains(cmd, "BODY.PEEK[]") {
					fullBodyFetches++
					if !strings.Contains(cmd, " 102 ") || strings.Contains(cmd, "101") {
						t.Fatalf("full body fetch must only target matched UID 102, got: %s", cmd)
					}
				}
			}
			if examineCount != 1 {
				t.Fatalf("fallback must not issue duplicate EXAMINE, got %d: %v", examineCount, commands)
			}
			if !includeBody && fullBodyFetches != 0 {
				t.Fatalf("includeBody=false must never download full BODY.PEEK[], got %d", fullBodyFetches)
			}
			if includeBody && fullBodyFetches != 1 {
				t.Fatalf("includeBody=true should fetch full body once for matched UIDs, got %d", fullBodyFetches)
			}
		})
	}
}

func TestPickupInFolderCapsFullBodiesToLimitAndSkipsEmptySince(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()

	var mu sync.Mutex
	var commands []string
	now := time.Now().UTC()
	go func() {
		defer remote.Close()
		fmt.Fprint(remote, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		scanner := bufio.NewScanner(remote)
		currentFolder := ""
		for scanner.Scan() {
			line := scanner.Text()
			mu.Lock()
			commands = append(commands, line)
			mu.Unlock()
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[1] {
			case "EXAMINE":
				if strings.Contains(strings.ToUpper(line), "JUNK") {
					currentFolder = "Junk"
					fmt.Fprintf(remote, "* 50 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
				} else {
					currentFolder = "INBOX"
					fmt.Fprintf(remote, "* 50 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
				}
			case "UID":
				if fields[2] == "SEARCH" {
					if currentFolder == "INBOX" {
						// 返回 4 封匹配 UID，超过 limit=2，触发两阶段头验证
						fmt.Fprintf(remote, "* SEARCH 11 12 13 14\r\n%s OK searched\r\n", fields[0])
					} else {
						// Junk 无论收件人搜索还是 SINCE 搜索都为空 -> 不应触发 90 封 header FETCH
						fmt.Fprintf(remote, "* SEARCH\r\n%s OK searched\r\n", fields[0])
					}
					continue
				}
				if fields[2] == "FETCH" {
					if strings.Contains(line, "HEADER.FIELDS") {
						for idx, uid := range []int{11, 12, 13, 14} {
							dt := now.Add(time.Duration(idx-10) * time.Minute).Format(time.RFC1123Z)
							hdr := "To: alias@icloud.com\r\n\r\n"
							fmt.Fprintf(remote, "* %d FETCH (UID %d INTERNALDATE \"%s\" FLAGS () ENVELOPE (\"%s\" \"M%d\" ((NIL NIL \"s\" \"e.com\")) NIL NIL ((NIL NIL \"alias\" \"icloud.com\")) NIL NIL NIL NIL) BODY[HEADER.FIELDS (To Cc Delivered-To X-Original-To Envelope-To X-Forwarded-To X-Apple-HME X-iCloud-HME)] {%d}\r\n%s)\r\n",
								idx+1, uid, now.Format("02-Jan-2006 15:04:05 -0700"), dt, uid, len(hdr), hdr)
						}
						fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
					} else {
						for idx, uid := range []int{13, 14} {
							dt := now.Add(time.Duration(idx-2) * time.Minute).Format(time.RFC1123Z)
							raw := fmt.Sprintf("To: alias@icloud.com\r\n\r\nBody %d", uid)
							fmt.Fprintf(remote, "* %d FETCH (UID %d INTERNALDATE \"%s\" FLAGS () ENVELOPE (\"%s\" \"M%d\" ((NIL NIL \"s\" \"e.com\")) NIL NIL ((NIL NIL \"alias\" \"icloud.com\")) NIL NIL NIL NIL) BODY[] {%d}\r\n%s)\r\n",
								idx+1, uid, now.Format("02-Jan-2006 15:04:05 -0700"), dt, uid, len(raw), raw)
						}
						fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
					}
				}
			default:
				fmt.Fprintf(remote, "%s BAD unexpected\r\n", fields[0])
			}
		}
	}()

	cli, err := imapclient.New(local)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{cli: cli}
	msgs, err := c.PickupByRecipient("alias@icloud.com", 2, 3, true)
	if err != nil {
		t.Fatalf("PickupByRecipient: %v", err)
	}
	if len(msgs) != 2 || msgs[0].UID != "14" || msgs[1].UID != "13" || msgs[0].Preview != "Body 14" {
		t.Fatalf("expected newest 2 verified messages with bodies, got %+v", msgs)
	}

	mu.Lock()
	defer mu.Unlock()
	headerFetchCount := 0
	bodyFetchCount := 0
	seqFetchCount := 0
	for _, cmd := range commands {
		if strings.Contains(cmd, "UID FETCH") && strings.Contains(cmd, "HEADER.FIELDS") {
			headerFetchCount++
		} else if strings.Contains(cmd, "UID FETCH") && strings.Contains(cmd, "BODY.PEEK[]") {
			bodyFetchCount++
			if strings.Contains(cmd, "11") || strings.Contains(cmd, "12") {
				t.Fatalf("full body fetch must only request newest limit=2 UIDs (13,14), got: %s", cmd)
			}
		} else if strings.Contains(cmd, " FETCH ") && !strings.Contains(cmd, "UID FETCH") {
			seqFetchCount++
		}
	}
	if headerFetchCount != 1 || bodyFetchCount != 1 || seqFetchCount != 0 {
		t.Fatalf("unexpected fetch profile: header=%d body=%d seq=%d cmds=%v", headerFetchCount, bodyFetchCount, seqFetchCount, commands)
	}
}

func TestPooledMultiFolderParallelScanAndFolderFilter(t *testing.T) {
	dialCount := 0
	var mu sync.Mutex
	p := NewPool()
	p.IdleTimeout = time.Hour
	p.dial = func(string, string) (*imapclient.Client, net.Conn, error) {
		mu.Lock()
		dialCount++
		mu.Unlock()
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			fmt.Fprint(remote, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
			scanner := bufio.NewScanner(remote)
			folder := ""
			now := time.Now().UTC()
			for scanner.Scan() {
				line := scanner.Text()
				fields := strings.Fields(line)
				if len(fields) < 2 {
					continue
				}
				switch fields[1] {
				case "EXAMINE":
					if strings.Contains(strings.ToUpper(line), "JUNK") {
						folder = "Junk"
					} else {
						folder = "INBOX"
					}
					fmt.Fprintf(remote, "* 1 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
				case "UID":
					if fields[2] == "SEARCH" {
						if folder == "Junk" {
							fmt.Fprintf(remote, "* SEARCH 202\r\n%s OK searched\r\n", fields[0])
						} else {
							fmt.Fprintf(remote, "* SEARCH 101\r\n%s OK searched\r\n", fields[0])
						}
						continue
					}
					uid := 101
					if folder == "Junk" {
						uid = 202
					}
					raw := fmt.Sprintf("To: alias@icloud.com\r\n\r\nFrom %s", folder)
					fmt.Fprintf(remote, "* 1 FETCH (UID %d INTERNALDATE \"%s\" FLAGS () ENVELOPE (\"%s\" \"%s\" ((NIL NIL \"s\" \"e.com\")) NIL NIL ((NIL NIL \"alias\" \"icloud.com\")) NIL NIL NIL NIL) BODY[] {%d}\r\n%s)\r\n",
						uid, now.Format("02-Jan-2006 15:04:05 -0700"), now.Format(time.RFC1123Z), folder, len(raw), raw)
					fmt.Fprintf(remote, "%s OK fetched\r\n", fields[0])
				case "LOGOUT":
					fmt.Fprintf(remote, "* BYE bye\r\n%s OK done\r\n", fields[0])
					return
				default:
					fmt.Fprintf(remote, "%s OK done\r\n", fields[0])
				}
			}
		}()
		cli, err := imapclient.New(local)
		return cli, local, err
	}
	t.Cleanup(p.CloseIdle)

	c := NewPooledClient("user@icloud.com", "pw", p)
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	allMsgs, err := c.PickupByRecipientInFolder("alias@icloud.com", "all", 5, 3, true)
	if err != nil {
		t.Fatalf("PickupByRecipientInFolder(all): %v", err)
	}
	if len(allMsgs) != 2 {
		t.Fatalf("expected 2 messages across INBOX+Junk, got %+v", allMsgs)
	}
	mu.Lock()
	gotDials := dialCount
	mu.Unlock()
	if gotDials != 2 {
		t.Fatalf("expected parallel scan to borrow a 2nd pooled connection, got %d dials", gotDials)
	}

	// 只扫 inbox 时只返回 INBOX 邮件且不额外拨号
	inboxMsgs, err := c.PickupByRecipientInFolder("alias@icloud.com", "inbox", 5, 3, true)
	if err != nil {
		t.Fatalf("PickupByRecipientInFolder(inbox): %v", err)
	}
	if len(inboxMsgs) != 1 || inboxMsgs[0].Folder != "INBOX" {
		t.Fatalf("expected 1 INBOX message, got %+v", inboxMsgs)
	}
}
