// Package mail 实现 iCloud 邮件 IMAP 读取客户端。
//
// 通过 Apple 应用专用密码连接 imap.mail.me.com:993,
// 拉取隐私邮箱别名收到的邮件。对应原 Python 项目 icloud_mail.py。
package mail

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-message/charset"
)

const (
	IMAPServer       = "imap.mail.me.com"
	IMAPPort         = 993
	maxHTMLBodyBytes = 512 * 1024
)

// Message 是一封邮件的摘要信息。
type Message struct {
	ID      string   `json:"id"`
	UID     string   `json:"uid,omitempty"`
	Folder  string   `json:"folder,omitempty"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Subject string   `json:"subject"`
	Date    string   `json:"date"`
	Preview string   `json:"preview"`
	HTML    string   `json:"html,omitempty"`
	Links   []string `json:"links,omitempty"`
	Unread  *bool    `json:"unread,omitempty"`
	match   string
}

// Folder describes a selectable IMAP mailbox.
type Folder struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// FullMessage 是一封邮件的完整内容(含正文)。
type FullMessage struct {
	Message
	Body        string `json:"body"`
	ContentType string `json:"content_type"`
}

// Client 是 iCloud 邮件 IMAP 客户端。
type Client struct {
	appleID     string
	appPassword string
	cli         *client.Client
	raw         net.Conn
	pool        *Pool
}

// NewClient 创建 IMAP 客户端。需在调用其它方法前先 Connect。
func NewClient(appleID, appPassword string) *Client {
	return &Client{appleID: appleID, appPassword: appPassword}
}

// NewPooledClient 创建从连接池借用连接的客户端。Disconnect 会把连接还回池中。
func NewPooledClient(appleID, appPassword string, pool *Pool) *Client {
	return &Client{appleID: appleID, appPassword: appPassword, pool: pool}
}

// captureDialer 记录底层 TCP 连接,供连接池清除读超时。
type captureDialer struct {
	timeout time.Duration
	conn    net.Conn
}

func (d *captureDialer) Dial(network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: d.timeout}).Dial(network, addr)
	if err != nil {
		return nil, err
	}
	// DialWithDialerTLS 只对 *net.Dialer 设置握手和问候超时,这里自己补上。
	if err := conn.SetDeadline(time.Now().Add(d.timeout)); err != nil {
		conn.Close()
		return nil, err
	}
	d.conn = conn
	return conn, nil
}

func dialIMAP(appleID, appPassword string) (*client.Client, net.Conn, error) {
	addr := fmt.Sprintf("%s:%d", IMAPServer, IMAPPort)
	dialer := &captureDialer{timeout: 10 * time.Second}
	cli, err := client.DialWithDialerTLS(dialer, addr, nil)
	if err != nil {
		if dialer.conn != nil {
			dialer.conn.Close()
		}
		return nil, nil, fmt.Errorf("IMAP 连接失败: %w", err)
	}
	cli.Timeout = 20 * time.Second
	if err := cli.Login(appleID, appPassword); err != nil {
		_ = cli.Terminate()
		return nil, nil, fmt.Errorf("IMAP 登录失败 — 请检查: 1) 应用专用密码是否正确 2) Apple ID: %s — %w", appleID, err)
	}
	return cli, dialer.conn, nil
}

// Connect 连接并登录 IMAP 服务器;使用连接池时优先复用空闲连接。
func (c *Client) Connect() error {
	var cli *client.Client
	var raw net.Conn
	var err error
	if c.pool != nil {
		cli, raw, err = c.pool.get(c.appleID, c.appPassword)
	} else {
		cli, raw, err = dialIMAP(c.appleID, c.appPassword)
	}
	if err != nil {
		return err
	}
	c.cli, c.raw = cli, raw
	return nil
}

// Disconnect 释放连接:使用连接池时归还,否则登出并关闭。
func (c *Client) Disconnect() {
	if c.cli == nil {
		return
	}
	if c.pool != nil {
		c.pool.put(c.appleID, c.appPassword, c.cli, c.raw)
	} else {
		_ = c.cli.Logout()
	}
	c.cli, c.raw = nil, nil
}

// InboxCount 返回收件箱邮件总数。
func (c *Client) InboxCount() (int, error) {
	if c.cli == nil {
		return 0, fmt.Errorf("未连接")
	}
	mbox, err := c.cli.Select("INBOX", false)
	if err != nil {
		return 0, err
	}
	return int(mbox.Messages), nil
}

// ListMailboxes returns selectable folders with normalized roles.
func (c *Client) ListMailboxes() ([]Folder, error) {
	if c.cli == nil {
		return nil, fmt.Errorf("未连接")
	}

	ch := make(chan *imap.MailboxInfo, 32)
	done := make(chan error, 1)
	go func() {
		done <- c.cli.List("", "*", ch)
	}()

	var folders []Folder
	for info := range ch {
		if hasAttr(info.Attributes, imap.NoSelectAttr) {
			continue
		}
		folders = append(folders, Folder{
			Name: info.Name,
			Role: folderRole(info.Name, info.Attributes),
		})
	}
	if err := <-done; err != nil {
		return nil, err
	}

	sort.SliceStable(folders, func(i, j int) bool {
		return folderSortRank(folders[i]) < folderSortRank(folders[j])
	})
	return folders, nil
}

// ListInbox 拉取收件箱最近 limit 封邮件摘要。
//
// days 用于过滤只看近 N 天的邮件(0 表示不限制)。
// 返回按时间倒序排列。
func (c *Client) ListInbox(limit int, days int) ([]Message, error) {
	return c.ListFolder("inbox", limit, days)
}

// ListInboxWithBodies 拉取收件箱最近邮件,并解析正文用于验证码识别。
func (c *Client) ListInboxWithBodies(limit int, days int) ([]Message, error) {
	return c.ListFolderWithBodies("inbox", limit, days)
}

// ListFolder 拉取指定文件夹的最近邮件摘要。folder 可用 inbox、junk、all 或真实 IMAP 文件夹名。
func (c *Client) ListFolder(folder string, limit int, days int) ([]Message, error) {
	return c.listFolder(folder, limit, days, false)
}

// ListFolderWithBodies 拉取指定文件夹的最近邮件,并解析正文用于验证码识别。
func (c *Client) ListFolderWithBodies(folder string, limit int, days int) ([]Message, error) {
	return c.listFolder(folder, limit, days, true)
}

func (c *Client) listFolder(folder string, limit int, days int, includeBody bool) ([]Message, error) {
	if c.cli == nil {
		return nil, fmt.Errorf("未连接")
	}
	if limit <= 0 {
		limit = 50
	}

	folders, err := c.resolveFolders(folder)
	if err != nil {
		return nil, err
	}

	var all []Message
	var folderErrors []error
	for _, name := range folders {
		messages, err := c.listMailbox(name, limit, days, includeBody)
		if err != nil {
			folderErrors = append(folderErrors, fmt.Errorf("%s: %w", name, err))
			continue
		}
		all = append(all, messages...)
	}
	sortMessages(all)
	if len(all) > limit {
		all = all[:limit]
	}
	return all, errors.Join(folderErrors...)
}

func (c *Client) listMailbox(folder string, limit int, days int, includeBody bool) ([]Message, error) {
	mbox, err := c.cli.Select(folder, true)
	if err != nil {
		return nil, err
	}
	total := int(mbox.Messages)
	if total == 0 {
		return []Message{}, nil
	}

	// 计算起始序号(只取最近 limit 封)
	from := uint32(1)
	if uint32(limit) < mbox.Messages {
		from = mbox.Messages - uint32(limit) + 1
	}

	seqset := new(imap.SeqSet)
	seqset.AddRange(from, mbox.Messages)

	items := []imap.FetchItem{
		imap.FetchUid,
		imap.FetchEnvelope,
		imap.FetchInternalDate,
		imap.FetchFlags,
	}
	parser := toMessageSummary
	if includeBody {
		section := &imap.BodySectionName{Peek: true}
		items = append(items, section.FetchItem())
		parser = toMessageWithBody
	}

	messages := make(chan *imap.Message, limit)
	done := make(chan error, 1)
	go func() {
		done <- c.cli.Fetch(seqset, items, messages)
	}()

	var out []Message
	for msg := range messages {
		m := parser(msg, folder)
		// days 过滤
		if days > 0 && olderThanDays(m.Date, days) {
			continue
		}
		out = append(out, m)
	}
	if err := <-done; err != nil {
		return nil, err
	}
	sortMessages(out)
	return out, nil
}

// FindByRecipient 查找发给指定隐私邮箱别名的邮件。
//
// 先尝试 IMAP TO 搜索;失败则拉取收件箱后本地过滤。
func (c *Client) FindByRecipient(recipient string, limit int, days int) ([]Message, error) {
	return c.FindByRecipientInFolder(recipient, "inbox", limit, days)
}

// FindByRecipientInFolder 查找指定文件夹中发给隐私邮箱别名的邮件。
func (c *Client) FindByRecipientInFolder(recipient string, folder string, limit int, days int) ([]Message, error) {
	return c.findByRecipientInFolder(recipient, folder, limit, days, false)
}

// FindByRecipientInFolderWithBodies 查找指定文件夹中发给隐私邮箱别名的邮件,并解析正文。
func (c *Client) FindByRecipientInFolderWithBodies(recipient string, folder string, limit int, days int) ([]Message, error) {
	return c.findByRecipientInFolder(recipient, folder, limit, days, true)
}

// parallelFolderSlots 限制多文件夹并行拉取时的额外连接并发数，避免触及 Apple IMAP 单账号并发上限。
var parallelFolderSlots = make(chan struct{}, 4)

type folderScanResult struct {
	messages []Message
	err      error
	fallback bool
}

func (c *Client) scanFolders(folders []string, scan func(cli *Client, folder string) ([]Message, error)) []folderScanResult {
	results := make([]folderScanResult, len(folders))
	if len(folders) == 0 {
		return results
	}
	if len(folders) == 1 || c.pool == nil {
		for i, name := range folders {
			results[i].messages, results[i].err = scan(c, name)
		}
		return results
	}

	var wg sync.WaitGroup
	for i := 1; i < len(folders); i++ {
		idx := i
		name := folders[i]
		select {
		case parallelFolderSlots <- struct{}{}:
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-parallelFolderSlots }()
				helper := NewPooledClient(c.appleID, c.appPassword, c.pool)
				if err := helper.Connect(); err != nil {
					results[idx].fallback = true
					return
				}
				defer helper.Disconnect()
				results[idx].messages, results[idx].err = scan(helper, name)
			}()
		default:
			results[idx].fallback = true
		}
	}

	results[0].messages, results[0].err = scan(c, folders[0])
	wg.Wait()

	for i := 1; i < len(folders); i++ {
		if results[i].fallback {
			results[i].fallback = false
			results[i].messages, results[i].err = scan(c, folders[i])
		}
	}
	return results
}

func (c *Client) findByRecipientInFolder(recipient string, folder string, limit int, days int, includeBody bool) ([]Message, error) {
	if c.cli == nil {
		return nil, fmt.Errorf("未连接")
	}
	if limit <= 0 {
		limit = 20
	}

	folders, err := c.resolveFolders(folder)
	if err != nil {
		return nil, err
	}

	results := c.scanFolders(folders, func(cli *Client, name string) ([]Message, error) {
		return cli.findByRecipientInMailbox(recipient, name, limit, days, includeBody)
	})

	var out []Message
	var folderErrors []error
	seen := map[string]bool{}
	for i, name := range folders {
		res := results[i]
		if res.err != nil {
			folderErrors = append(folderErrors, fmt.Errorf("%s: %w", name, res.err))
			continue
		}
		for _, m := range res.messages {
			key := m.Folder + ":" + m.UID
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, m)
		}
	}
	sortMessages(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, errors.Join(folderErrors...)
}

func (c *Client) findByRecipientInMailbox(recipient string, folder string, limit int, days int, includeBody bool) ([]Message, error) {
	// 先尝试服务端 TO/X-iCloud-HME 联合搜索；部分 Hide My Email 邮件会把收件人改写，未命中时再走轻量化两阶段兜底。
	mbox, err := c.cli.Select(folder, true)
	if err != nil {
		return nil, err
	}
	if mbox.Messages == 0 {
		return []Message{}, nil
	}
	uids, err := c.searchRecipientUIDs(recipient, days)
	if err == nil && len(uids) > 0 {
		return c.fetchByUIDs(uids, folder, limit, includeBody)
	}

	return c.fallbackFindByRecipient(mbox, recipient, folder, limit, days, includeBody)
}

func (c *Client) searchRecipientUIDs(recipient string, days int) ([]uint32, error) {
	to := imap.NewSearchCriteria()
	to.Header.Add("To", recipient)
	hme := imap.NewSearchCriteria()
	hme.Header.Add(applePickupHeader, recipient)
	combined := &imap.SearchCriteria{
		Or: [][2]*imap.SearchCriteria{{to, hme}},
	}
	if days > 0 {
		combined.Since = time.Now().AddDate(0, 0, -days)
	}
	uids, err := c.cli.UidSearch(combined)
	if err == nil {
		return uids, nil
	}

	// 部分兼容层不支持 OR 搜索时降级为单条 TO 搜索
	fallback := imap.NewSearchCriteria()
	fallback.Header.Add("To", recipient)
	if days > 0 {
		fallback.Since = time.Now().AddDate(0, 0, -days)
	}
	return c.cli.UidSearch(fallback)
}

// fallbackFindByRecipient 在服务端收件人搜索未命中时，避免重复 SELECT 和无差别下载完整正文：
// 1) days>0 时先用 UID SEARCH SINCE 过滤时间窗口，空窗口直接返回；
// 2) 第一阶段仅拉取 Envelope + 收件人相关头字段（几百字节/封）本地匹配；
// 3) 仅在 includeBody=true 且存在命中邮件时，第二阶段按 UID 精确拉取 <=limit 封正文。
func (c *Client) fallbackFindByRecipient(mbox *imap.MailboxStatus, recipient, folder string, limit, days int, includeBody bool) ([]Message, error) {
	scanLimit := limit * 3
	if scanLimit < 30 {
		scanLimit = 30
	}
	if scanLimit > 90 {
		scanLimit = 90
	}

	fetchFn := c.cli.Fetch
	seqset := new(imap.SeqSet)
	usedUIDFetch := false
	if days > 0 {
		sinceCriteria := imap.NewSearchCriteria()
		sinceCriteria.Since = time.Now().AddDate(0, 0, -days)
		if recentUIDs, err := c.cli.UidSearch(sinceCriteria); err == nil {
			if len(recentUIDs) == 0 {
				return []Message{}, nil
			}
			sort.Slice(recentUIDs, func(i, j int) bool { return recentUIDs[i] < recentUIDs[j] })
			if len(recentUIDs) > scanLimit {
				recentUIDs = recentUIDs[len(recentUIDs)-scanLimit:]
			}
			seqset.AddNum(recentUIDs...)
			fetchFn = c.cli.UidFetch
			usedUIDFetch = true
		}
	}
	if !usedUIDFetch {
		from := uint32(1)
		if uint32(scanLimit) < mbox.Messages {
			from = mbox.Messages - uint32(scanLimit) + 1
		}
		seqset.AddRange(from, mbox.Messages)
	}

	section := &imap.BodySectionName{Peek: true}
	section.Specifier = imap.HeaderSpecifier
	section.Fields = append(append([]string(nil), pickupRecipientHeaders...), applePickupHeader)
	items := []imap.FetchItem{
		imap.FetchUid,
		imap.FetchEnvelope,
		imap.FetchInternalDate,
		imap.FetchFlags,
		section.FetchItem(),
	}

	stream := make(chan *imap.Message, scanLimit)
	done := make(chan error, 1)
	go func() {
		done <- fetchFn(seqset, items, stream)
	}()

	var matched []Message
	for msg := range stream {
		m := toMessageSummary(msg, folder)
		if days > 0 && olderThanDays(m.Date, days) {
			continue
		}
		r := msg.GetBody(section)
		if r == nil {
			for _, lit := range msg.Body {
				r = lit
				break
			}
		}
		if r != nil {
			raw, _ := io.ReadAll(r)
			if parsed, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
				m.match = headersText(parsed.Header)
			} else if len(raw) > 0 {
				m.match = string(raw)
			}
		}
		if m.matches(recipient) {
			matched = append(matched, m)
		}
	}
	if err := <-done; err != nil {
		return nil, err
	}
	sortMessages(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	if !includeBody || len(matched) == 0 {
		return matched, nil
	}

	matchedUIDs := make([]uint32, 0, len(matched))
	for _, m := range matched {
		if uid, err := strconv.ParseUint(m.UID, 10, 32); err == nil && uid != 0 {
			matchedUIDs = append(matchedUIDs, uint32(uid))
		}
	}
	if len(matchedUIDs) == 0 {
		return matched, nil
	}
	return c.fetchByUIDs(matchedUIDs, folder, limit, true)
}

var pickupRecipientHeaders = []string{"To", "Cc", "Delivered-To", "X-Original-To", "Envelope-To", "X-Forwarded-To", "X-Apple-HME"}

const applePickupHeader = "X-iCloud-HME"

var ErrPickupNeedsIMAP = errors.New("IMAP is required to verify individual pickup messages")

func (c *Client) PickupByRecipient(recipient string, limit, days int, includeBody bool) ([]Message, error) {
	return c.PickupByRecipientInFolder(recipient, "all", limit, days, includeBody)
}

// PickupByRecipientInFolder 按文件夹拉取并精确校验收件人邮件。
// folder 支持 all（默认，INBOX+Junk）、inbox、junk。
func (c *Client) PickupByRecipientInFolder(recipient, folder string, limit, days int, includeBody bool) ([]Message, error) {
	if c.cli == nil {
		return nil, fmt.Errorf("未连接")
	}
	if limit <= 0 {
		limit = 1
	}
	var folders []string
	switch strings.ToLower(strings.TrimSpace(folder)) {
	case "inbox":
		folders = []string{"INBOX"}
	case "junk", "spam":
		folders = []string{"Junk"}
	default:
		folders = []string{"INBOX", "Junk"}
	}

	results := c.scanFolders(folders, func(cli *Client, name string) ([]Message, error) {
		return cli.pickupInFolder(name, recipient, limit, days, includeBody)
	})

	messages := make([]Message, 0, limit)
	for i, name := range folders {
		if results[i].err != nil {
			return nil, fmt.Errorf("%s: %w", name, results[i].err)
		}
		messages = append(messages, results[i].messages...)
	}
	sortMessages(messages)
	return messages[:min(len(messages), limit)], nil
}

func (c *Client) pickupInFolder(folder, recipient string, limit, days int, includeBody bool) ([]Message, error) {
	mailbox, err := c.cli.Select(folder, true)
	if err != nil {
		return nil, err
	}
	if mailbox.Messages == 0 {
		return nil, nil
	}
	to := imap.NewSearchCriteria()
	to.Header.Add("To", recipient)
	forwarded := imap.NewSearchCriteria()
	forwarded.Header.Add(applePickupHeader, recipient)
	since := time.Now().AddDate(0, 0, -days)
	search := &imap.SearchCriteria{Since: since, Or: [][2]*imap.SearchCriteria{{to, forwarded}}}
	uids, err := c.cli.UidSearch(search)
	if err == nil && len(uids) > 0 {
		sort.Slice(uids, func(left, right int) bool { return uids[left] < uids[right] })
		if allowed := limit * 3; len(uids) > allowed {
			uids = uids[len(uids)-allowed:]
		}
		seqset := new(imap.SeqSet)
		seqset.AddNum(uids...)
		if !includeBody || len(uids) <= limit {
			matches, err := c.fetchPickup(c.cli.UidFetch, seqset, folder, recipient, since, includeBody)
			if err != nil || len(matches) > 0 {
				return matches, err
			}
		} else {
			// 候选 UID 多于 limit 时先只拉收件人头校验，避免下载 limit*3 封完整正文。
			matches, err := c.fetchPickup(c.cli.UidFetch, seqset, folder, recipient, since, false)
			if err != nil {
				return nil, err
			}
			if len(matches) > 0 {
				return c.fetchPickupBodies(matches, folder, recipient, since, limit)
			}
		}
	}

	fetchFn := c.cli.Fetch
	seqset := new(imap.SeqSet)
	usedUIDFetch := false
	if days > 0 {
		sinceCriteria := imap.NewSearchCriteria()
		sinceCriteria.Since = since
		if recentUIDs, sErr := c.cli.UidSearch(sinceCriteria); sErr == nil {
			if len(recentUIDs) == 0 {
				return nil, nil
			}
			sort.Slice(recentUIDs, func(i, j int) bool { return recentUIDs[i] < recentUIDs[j] })
			if len(recentUIDs) > 90 {
				recentUIDs = recentUIDs[len(recentUIDs)-90:]
			}
			seqset.AddNum(recentUIDs...)
			fetchFn = c.cli.UidFetch
			usedUIDFetch = true
		}
	}
	if !usedUIDFetch {
		seqset.AddRange(mailbox.Messages-min(mailbox.Messages, 90)+1, mailbox.Messages)
	}
	matches, err := c.fetchPickup(fetchFn, seqset, folder, recipient, since, false)
	if err != nil || !includeBody || len(matches) == 0 {
		return matches, err
	}
	return c.fetchPickupBodies(matches, folder, recipient, since, limit)
}

func (c *Client) fetchPickupBodies(matches []Message, folder, recipient string, since time.Time, limit int) ([]Message, error) {
	sortMessages(matches)
	uidsToRead := new(imap.SeqSet)
	for _, message := range matches[:min(len(matches), limit)] {
		uid, err := strconv.ParseUint(message.UID, 10, 32)
		if err == nil && uid != 0 {
			uidsToRead.AddNum(uint32(uid))
		}
	}
	if uidsToRead.Empty() {
		return matches, nil
	}
	return c.fetchPickup(c.cli.UidFetch, uidsToRead, folder, recipient, since, true)
}

func (c *Client) fetchPickup(fetch func(*imap.SeqSet, []imap.FetchItem, chan *imap.Message) error, seqset *imap.SeqSet, folder, recipient string, since time.Time, includeBody bool) ([]Message, error) {
	section := &imap.BodySectionName{Peek: true}
	if !includeBody {
		section.Specifier = imap.HeaderSpecifier
		section.Fields = append(append([]string(nil), pickupRecipientHeaders...), applePickupHeader)
	}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchFlags, section.FetchItem()}
	stream := make(chan *imap.Message, 16)
	done := make(chan error, 1)
	go func() { done <- fetch(seqset, items, stream) }()
	var messages []Message
	for item := range stream {
		if !item.InternalDate.IsZero() && item.InternalDate.Before(since) {
			continue
		}
		payload := item.GetBody(section)
		if payload == nil {
			continue
		}
		parsed, err := mail.ReadMessage(payload)
		if err != nil || !pickupRecipientMatches(parsed.Header, recipient) {
			continue
		}
		message := toMessageSummary(item, folder)
		if includeBody {
			if parts, err := readBodyParts(parsed); err == nil {
				message.Preview = parts.Text
				message.HTML = parts.HTML
				message.Links = parts.Links
			}
		}
		messages = append(messages, message)
	}
	if err := <-done; err != nil {
		return nil, err
	}
	return messages, nil
}

func pickupRecipientMatches(headers mail.Header, recipient string) bool {
	for _, value := range textproto.MIMEHeader(headers).Values(applePickupHeader) {
		field, _, _ := strings.Cut(value, ";")
		address, ok := strings.CutPrefix(strings.TrimSpace(field), "p=")
		if ok && strings.EqualFold(strings.TrimSpace(address), recipient) {
			return true
		}
	}
	for _, name := range pickupRecipientHeaders {
		for _, value := range textproto.MIMEHeader(headers).Values(name) {
			addresses, err := mail.ParseAddressList(value)
			if err != nil {
				continue
			}
			for _, address := range addresses {
				if strings.EqualFold(address.Address, recipient) {
					return true
				}
			}
		}
	}
	return false
}

func (c *Client) fetchByUIDs(uids []uint32, folder string, limit int, includeBody bool) ([]Message, error) {
	if len(uids) == 0 {
		return []Message{}, nil
	}
	sortedUIDs := append([]uint32(nil), uids...)
	sort.Slice(sortedUIDs, func(i, j int) bool { return sortedUIDs[i] < sortedUIDs[j] })
	// 取最近 limit 条(UID 倒序)
	if len(sortedUIDs) > limit {
		sortedUIDs = sortedUIDs[len(sortedUIDs)-limit:]
	}
	seqset := new(imap.SeqSet)
	for _, uid := range sortedUIDs {
		seqset.AddNum(uid)
	}

	items := []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchFlags}
	parser := toMessageSummary
	if includeBody {
		section := &imap.BodySectionName{Peek: true}
		items = append(items, section.FetchItem())
		parser = toMessageWithBody
	}
	messages := make(chan *imap.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.cli.UidFetch(seqset, items, messages)
	}()

	var out []Message
	for msg := range messages {
		out = append(out, parser(msg, folder))
	}
	if err := <-done; err != nil {
		return nil, err
	}
	sortMessages(out)
	return out, nil
}

// GetFull 获取单封邮件的完整内容(含正文)。
func (c *Client) GetFull(uid uint32) (*FullMessage, error) {
	return c.GetFullInFolder("INBOX", uid)
}

// GetFullInFolder 获取指定文件夹中单封邮件的完整内容。
func (c *Client) GetFullInFolder(folder string, uid uint32) (*FullMessage, error) {
	messages, err := c.GetFullBatchInFolder(folder, []uint32{uid})
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("邮件不存在 (uid=%d)", uid)
	}
	return messages[0], nil
}

// GetFullBatchInFolder 批量获取指定文件夹中的完整邮件内容。
func (c *Client) GetFullBatchInFolder(folder string, uids []uint32) ([]*FullMessage, error) {
	if c.cli == nil {
		return nil, fmt.Errorf("未连接")
	}
	if folder == "" {
		folder = "INBOX"
	}
	if len(uids) == 0 {
		return []*FullMessage{}, nil
	}
	if _, err := c.cli.Select(folder, true); err != nil {
		return nil, err
	}

	seqset := new(imap.SeqSet)
	for _, uid := range uids {
		seqset.AddNum(uid)
	}

	section := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchFlags, section.FetchItem()}
	messages := make(chan *imap.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.cli.UidFetch(seqset, items, messages)
	}()

	var out []*FullMessage
	for msg := range messages {
		if msg == nil {
			continue
		}
		message := toMessage(msg, folder)
		full := &FullMessage{Message: message}
		if r := msg.GetBody(section); r != nil {
			if em, err := mail.ReadMessage(r); err == nil {
				if parts, err := readBodyParts(em); err == nil {
					full.Body = parts.Text
					full.Preview = parts.Text
					full.HTML = parts.HTML
					full.Links = parts.Links
				}
				full.ContentType = em.Header.Get("Content-Type")
			}
		}
		out = append(out, full)
	}
	if err := <-done; err != nil {
		return nil, err
	}
	sortFullMessages(out)
	return out, nil
}

// ---- 解析工具 ----

func toMessage(msg *imap.Message, folder string) Message {
	m := Message{}
	if msg == nil {
		return m
	}
	if _, fetched := msg.Items[imap.FetchFlags]; fetched || msg.Flags != nil {
		unread := !hasAttr(msg.Flags, imap.SeenFlag)
		m.Unread = &unread
	}
	if msg.Uid > 0 {
		m.UID = fmt.Sprintf("%d", msg.Uid)
		if folder != "" {
			m.ID = fmt.Sprintf("%s:%d", folder, msg.Uid)
			m.Folder = folder
		} else {
			m.ID = fmt.Sprintf("%d", msg.Uid)
		}
	}
	if msg.Envelope != nil {
		if len(msg.Envelope.From) > 0 {
			m.From = msg.Envelope.From[0].Address()
		}
		if len(msg.Envelope.To) > 0 {
			addrs := make([]string, 0, len(msg.Envelope.To))
			for _, a := range msg.Envelope.To {
				addrs = append(addrs, a.Address())
			}
			m.To = strings.Join(addrs, ", ")
		}
		m.Subject = decodeHeader(msg.Envelope.Subject)
		if !msg.Envelope.Date.IsZero() {
			m.Date = FormatMessageTime(msg.Envelope.Date)
		}
	}
	if m.From != "" {
		m.From = decodeHeader(m.From)
	}
	if m.To != "" {
		m.To = decodeHeader(m.To)
	}
	if m.Date == "" && !msg.InternalDate.IsZero() {
		m.Date = FormatMessageTime(msg.InternalDate)
	}
	return m
}

func toMessageSummary(msg *imap.Message, folder string) Message {
	return toMessage(msg, folder)
}

// toMessageWithBody 在 toMessage 基础上解析正文填充 Preview、HTML 和 Links(供 OTP/魔法链接提取)。
func toMessageWithBody(msg *imap.Message, folder string) Message {
	m := toMessage(msg, folder)
	if r := msg.GetBody(&imap.BodySectionName{}); r != nil {
		if em, err := mail.ReadMessage(r); err == nil {
			if parts, err := readBodyParts(em); err == nil {
				m.Preview = parts.Text
				m.HTML = parts.HTML
				m.Links = parts.Links
			}
			m.match = strings.Join([]string{
				m.From,
				m.To,
				m.Subject,
				headersText(em.Header),
				m.Preview,
			}, "\n")
		}
	}
	return m
}

// decodeHeader 解码 RFC 2047 编码的邮件头(如 =?UTF-8?B?xxx?=)。
func decodeHeader(s string) string {
	if s == "" {
		return ""
	}
	dec := mime.WordDecoder{CharsetReader: charset.Reader}
	out, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

func (c *Client) resolveFolders(folder string) ([]string, error) {
	folder = strings.TrimSpace(folder)
	role := strings.ToLower(folder)
	if folder == "" || role == "inbox" {
		return []string{"INBOX"}, nil
	}
	if role == "all" {
		return []string{"INBOX", "Junk"}, nil
	}
	if role == "junk" || role == "spam" {
		return []string{"Junk"}, nil
	}

	mailboxes, err := c.ListMailboxes()
	if err != nil {
		return []string{folder}, nil
	}

	var names []string
	for _, mbox := range mailboxes {
		switch role {
		case "all":
			if mbox.Role == "inbox" || mbox.Role == "junk" {
				names = append(names, mbox.Name)
			}
		case "junk", "spam":
			if mbox.Role == "junk" {
				names = append(names, mbox.Name)
			}
		default:
			if strings.EqualFold(mbox.Name, folder) || strings.EqualFold(mbox.Role, role) {
				names = append(names, mbox.Name)
			}
		}
	}
	if len(names) == 0 {
		if role == "all" {
			return []string{"INBOX", "Junk"}, nil
		}
		return []string{folder}, nil
	}
	return names, nil
}

func hasAttr(attrs []string, attr string) bool {
	for _, item := range attrs {
		if strings.EqualFold(item, attr) {
			return true
		}
	}
	return false
}

func folderRole(name string, attrs []string) string {
	switch {
	case strings.EqualFold(name, "INBOX"):
		return "inbox"
	case hasAttr(attrs, imap.JunkAttr):
		return "junk"
	case hasAttr(attrs, imap.SentAttr):
		return "sent"
	case hasAttr(attrs, imap.DraftsAttr):
		return "drafts"
	case hasAttr(attrs, imap.TrashAttr):
		return "trash"
	case hasAttr(attrs, imap.ArchiveAttr):
		return "archive"
	}

	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "junk"), strings.Contains(lower, "spam"), strings.Contains(lower, "bulk"):
		return "junk"
	case strings.Contains(lower, "sent"):
		return "sent"
	case strings.Contains(lower, "draft"):
		return "drafts"
	case strings.Contains(lower, "trash"), strings.Contains(lower, "deleted"):
		return "trash"
	case strings.Contains(lower, "archive"):
		return "archive"
	default:
		return "custom"
	}
}

func folderSortRank(folder Folder) int {
	switch folder.Role {
	case "inbox":
		return 0
	case "junk":
		return 1
	case "archive":
		return 2
	case "sent":
		return 3
	case "drafts":
		return 4
	case "trash":
		return 5
	default:
		return 10
	}
}

func sortMessages(messages []Message) {
	sort.SliceStable(messages, func(i, j int) bool {
		ti, _ := parseMessageDate(messages[i].Date)
		tj, _ := parseMessageDate(messages[j].Date)
		if ti.IsZero() || tj.IsZero() {
			return messages[i].Date > messages[j].Date
		}
		return ti.After(tj)
	})
}

func sortFullMessages(messages []*FullMessage) {
	sort.SliceStable(messages, func(i, j int) bool {
		ti, _ := parseMessageDate(messages[i].Date)
		tj, _ := parseMessageDate(messages[j].Date)
		if ti.IsZero() || tj.IsZero() {
			return messages[i].Date > messages[j].Date
		}
		return ti.After(tj)
	})
}

func olderThanDays(value string, days int) bool {
	t, err := parseMessageDate(value)
	if err != nil {
		return false
	}
	return time.Since(t) > time.Duration(days)*24*time.Hour
}

// MessageZone 是邮件时间统一使用的时区(UTC+8,北京时间,无夏令时)。
// 用固定偏移而不是 Asia/Shanghai,不依赖容器里的 tzdata。
var MessageZone = time.FixedZone("UTC+8", 8*60*60)

// FormatMessageTime 把邮件时间换算到 UTC+8,输出 RFC3339(例如 2026-11-25T15:52:32+08:00)。
// 发件人头里的时区、IMAP 服务器时区和容器的 UTC 各不相同,统一后 API 和页面显示一致。
func FormatMessageTime(t time.Time) string {
	return t.In(MessageZone).Format(time.RFC3339)
}

// DisplayMessageTime 把 RFC3339 等格式的邮件时间显示为 "2006-01-02 15:04:05"(UTC+8)。
// 无法解析时原样返回。
func DisplayMessageTime(value string) string {
	t, err := parseMessageDate(value)
	if err != nil {
		return value
	}
	return t.In(MessageZone).Format("2006-01-02 15:04:05")
}

func parseMessageDate(value string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, time.RFC1123Z, time.RFC1123} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析邮件时间: %s", value)
}

func headersText(header mail.Header) string {
	var builder strings.Builder
	for key, values := range header {
		builder.WriteString(key)
		builder.WriteString(": ")
		builder.WriteString(strings.Join(values, ", "))
		builder.WriteByte('\n')
	}
	return builder.String()
}

func (m Message) matches(recipient string) bool {
	needle := strings.ToLower(strings.TrimSpace(recipient))
	if needle == "" {
		return true
	}
	text := strings.ToLower(strings.Join([]string{
		m.From,
		m.To,
		m.Subject,
		m.Preview,
		m.match,
	}, "\n"))
	return strings.Contains(text, needle)
}

var (
	htmlCommentBlock  = regexp.MustCompile(`(?is)<!--.*?-->`)
	htmlHeadBlock     = regexp.MustCompile(`(?is)<head[^>]*>.*?</head>`)
	htmlStyleBlock    = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	htmlScriptBlock   = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	htmlNoscriptBlock = regexp.MustCompile(`(?is)<noscript[^>]*>.*?</noscript>`)
	htmlTag           = regexp.MustCompile(`<[^>]+>`)
	htmlAnchorHref    = regexp.MustCompile(`(?is)<a\b[^>]*?\bhref\s*=\s*(?:"([^"]+)"|'([^']+)'|([^\s"'<>]+))`)
	rawHTTPURL        = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	blankLines        = regexp.MustCompile(`\n{3,}`)
)

type parsedBody struct {
	Text  string
	HTML  string
	Links []string
}

type mimeBodyParts struct {
	plain string
	html  string
	other string
}

// readBody 读取邮件正文,优先 text/plain,其次从 HTML 提取纯文本。
func readBody(msg *mail.Message) (string, error) {
	parts, err := readBodyParts(msg)
	if err != nil {
		return "", err
	}
	return parts.Text, nil
}

// readBodyParts 解析邮件正文,同时保留纯文本、原始 HTML 及提取的链接列表。
func readBodyParts(msg *mail.Message) (parsedBody, error) {
	collected, err := collectMIMEBody(msg.Header, msg.Body)
	if err != nil {
		return parsedBody{}, err
	}
	text := strings.TrimSpace(collected.plain)
	if text == "" && collected.html != "" {
		text = stripHTML(collected.html)
	}
	if text == "" {
		text = strings.TrimSpace(collected.other)
	}
	rawHTML := strings.TrimSpace(collected.html)
	links := extractLinks(rawHTML, collected.plain)
	return parsedBody{
		Text:  text,
		HTML:  truncateUTF8(rawHTML, maxHTMLBodyBytes),
		Links: links,
	}, nil
}

func collectMIMEBody(header mail.Header, body io.Reader) (mimeBodyParts, error) {
	ct := header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	}
	mediaType = strings.ToLower(mediaType)

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return mimeBodyParts{}, fmt.Errorf("multipart 邮件缺少 boundary")
		}
		return collectMultipartBody(body, boundary)
	}

	raw, err := io.ReadAll(decodeTransfer(header.Get("Content-Transfer-Encoding"), body))
	if err != nil {
		return mimeBodyParts{}, err
	}
	text := decodeBodyCharset(raw, ct)
	switch mediaType {
	case "", "text/plain":
		return mimeBodyParts{plain: text}, nil
	case "text/html":
		return mimeBodyParts{html: text}, nil
	default:
		return mimeBodyParts{other: text}, nil
	}
}

func collectMultipartBody(body io.Reader, boundary string) (mimeBodyParts, error) {
	mr := multipart.NewReader(body, boundary)
	var out mimeBodyParts

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if out.plain == "" && out.html == "" && out.other == "" {
				return mimeBodyParts{}, err
			}
			break
		}

		disposition, _, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if strings.EqualFold(disposition, "attachment") {
			part.Close()
			continue
		}
		partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		partType = strings.ToLower(partType)
		if partType != "" && !strings.HasPrefix(partType, "text/") && !strings.HasPrefix(partType, "multipart/") {
			part.Close()
			continue
		}

		sub, err := collectMIMEBody(mail.Header(part.Header), part)
		part.Close()
		if err != nil {
			continue
		}
		if out.plain == "" && strings.TrimSpace(sub.plain) != "" {
			out.plain = sub.plain
		}
		if out.html == "" && strings.TrimSpace(sub.html) != "" {
			out.html = sub.html
		}
		if out.other == "" && strings.TrimSpace(sub.other) != "" {
			out.other = sub.other
		}
	}

	return out, nil
}

func extractLinks(rawHTML, plain string) []string {
	var links []string
	seen := make(map[string]struct{})
	add := func(raw string, trimPunct bool) {
		u := strings.TrimSpace(stdhtml.UnescapeString(raw))
		if trimPunct {
			u = trimURLTrailingPunct(u)
		}
		lower := strings.ToLower(u)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return
		}
		schemeEnd := strings.Index(u, "://") + 3
		if schemeEnd >= len(u) || strings.HasPrefix(u[schemeEnd:], "/") {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		links = append(links, u)
	}

	if rawHTML != "" {
		for _, m := range htmlAnchorHref.FindAllStringSubmatch(rawHTML, -1) {
			href := m[1]
			if href == "" {
				href = m[2]
			}
			if href == "" {
				href = m[3]
			}
			add(href, false)
		}
	}
	if plain != "" {
		for _, m := range rawHTTPURL.FindAllString(plain, -1) {
			add(m, true)
		}
	}
	if rawHTML != "" {
		for _, m := range rawHTTPURL.FindAllString(rawHTML, -1) {
			add(m, true)
		}
	}
	return links
}

func trimURLTrailingPunct(u string) string {
	for len(u) > 0 {
		last := u[len(u)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?', '>', ']':
			u = u[:len(u)-1]
		case ')':
			if strings.Count(u, "(") < strings.Count(u, ")") {
				u = u[:len(u)-1]
			} else {
				return u
			}
		default:
			return u
		}
	}
	return u
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end]
}

func decodeTransfer(encoding string, body io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		return quotedprintable.NewReader(body)
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, body)
	default:
		return body
	}
}

func decodeBodyCharset(raw []byte, contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return string(raw)
	}
	name := params["charset"]
	if name == "" || strings.EqualFold(name, "utf-8") || strings.EqualFold(name, "us-ascii") {
		return string(raw)
	}
	reader, err := charset.Reader(name, bytes.NewReader(raw))
	if err != nil {
		return string(raw)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return string(raw)
	}
	return string(decoded)
}

// stripHTML removes markup and non-content blocks, leaving readable text.
func stripHTML(markup string) string {
	markup = htmlCommentBlock.ReplaceAllString(markup, "")
	markup = htmlHeadBlock.ReplaceAllString(markup, "")
	markup = htmlStyleBlock.ReplaceAllString(markup, "")
	markup = htmlScriptBlock.ReplaceAllString(markup, "")
	markup = htmlNoscriptBlock.ReplaceAllString(markup, "")

	breakTags := []string{"<br>", "<br/>", "<br />", "</p>", "</div>", "</tr>", "</h1>", "</h2>", "</h3>", "</li>"}
	for _, tag := range breakTags {
		markup = strings.ReplaceAll(markup, tag, "\n")
		markup = strings.ReplaceAll(markup, strings.ToUpper(tag), "\n")
	}
	markup = strings.ReplaceAll(markup, "<li>", "\n- ")
	markup = strings.ReplaceAll(markup, "<LI>", "\n- ")

	markup = htmlTag.ReplaceAllString(markup, "")
	markup = stdhtml.UnescapeString(markup)
	markup = strings.ReplaceAll(markup, "\u00a0", " ")

	lines := strings.Split(markup, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
