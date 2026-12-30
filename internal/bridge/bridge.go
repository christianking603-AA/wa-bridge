// Package bridge connects the owner's WhatsApp accounts as linked devices and
// writes everything they receive to the log. It is read-only by design:
// there is no code here that sends a message, a read receipt, a presence
// update or a typing indicator. internal/safety's test fails the build if
// any such call appears.
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"wabridge/internal/msgparse"
	logstore "wabridge/internal/store"
)

// DeviceName is what the owner sees in WhatsApp under Linked devices.
const DeviceName = "WhatsApp bridge"

// Config holds paths and limits.
type Config struct {
	DataDir       string // root of the private, encrypted data folder
	MaxMediaBytes int64  // larger attachments are logged but not downloaded
	WALogLevel    string // whatsmeow's own log level (WARN by default)
}

// SessionDBPath is whatsmeow's session store: as powerful as the phone itself.
func (c Config) SessionDBPath() string { return filepath.Join(c.DataDir, "session", "session.db") }

// LogDBPath is the bridge's own message log.
func (c Config) LogDBPath() string { return filepath.Join(c.DataDir, "db", "bridge.db") }

// MediaDir holds downloaded attachments.
func (c Config) MediaDir() string { return filepath.Join(c.DataDir, "media") }

var configureOnce sync.Once

// ConfigureDevice sets how the bridge presents itself when linking: a
// desktop client that asks the phone for its full history, with no day or
// size cap ("copy absolutely everything").
func ConfigureDevice() {
	configureOnce.Do(func() {
		waStore.SetOSInfo(DeviceName, [3]uint32{1, 0, 0})
		waStore.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
		waStore.DeviceProps.RequireFullSync = proto.Bool(true)
		if h := waStore.DeviceProps.HistorySyncConfig; h != nil {
			h.FullSyncDaysLimit = nil
			h.FullSyncSizeMbLimit = nil
			h.StorageQuotaMb = proto.Uint32(102400)
		}
	})
}

// OpenSessions opens whatsmeow's session store.
func OpenSessions(ctx context.Context, cfg Config) (*sqlstore.Container, error) {
	dsn := "file:" + cfg.SessionDBPath() + "?_foreign_keys=on&_busy_timeout=10000&_journal_mode=WAL"
	return sqlstore.New(ctx, "sqlite3", dsn, waLog.Stdout("session", logLevel(cfg), false))
}

func logLevel(cfg Config) string {
	if cfg.WALogLevel == "" {
		return "WARN"
	}
	return cfg.WALogLevel
}

// Account is one linked WhatsApp account.
type Account struct {
	Name   string
	Client *whatsmeow.Client
	cfg    Config
	st     *logstore.Store
	log    *log.Logger

	mediaWake  chan struct{}
	groupNames sync.Map // chat JID -> struct{}: looked up once
	named      sync.Map // direct chat JID -> struct{}: contact name checked once per run

	mu        sync.Mutex
	connected bool
	lastEvent time.Time

	// backfill (backfill.go)
	lastAnswer   time.Time // latest on-demand history chunk
	lastFullSync time.Time // latest chunk of the first sync
	unanswered   int       // backfill requests since the last answer

	// counters for progress lines (never content)
	historyMsgs int64
	liveMsgs    int64
}

// NewAccount wraps a whatsmeow device for logging.
func NewAccount(name string, device *waStore.Device, cfg Config, st *logstore.Store, lg *log.Logger) *Account {
	ConfigureDevice()
	cli := whatsmeow.NewClient(device, waLog.Stdout("wa-"+name, logLevel(cfg), false))
	// Emit chat state (read, muted, archived) even on the first full sync.
	cli.EmitAppStateEventsOnFullSync = true
	a := &Account{
		Name:      name,
		Client:    cli,
		cfg:       cfg,
		st:        st,
		log:       lg,
		mediaWake: make(chan struct{}, 1),
	}
	cli.AddEventHandler(a.handle)
	return a
}

// Status is a snapshot for the health file.
type Status struct {
	Account   string    `json:"account"`
	Connected bool      `json:"connected"`
	LoggedIn  bool      `json:"logged_in"`
	LastEvent time.Time `json:"last_event"`
}

// Status reports connection health.
func (a *Account) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Status{Account: a.Name, Connected: a.Client.IsConnected(), LoggedIn: a.Client.IsLoggedIn(), LastEvent: a.lastEvent}
}

func (a *Account) seen() {
	a.mu.Lock()
	a.lastEvent = time.Now()
	a.mu.Unlock()
}

func (a *Account) handle(evt any) {
	ctx := context.Background()
	a.seen()
	switch v := evt.(type) {
	case *events.Message:
		a.onMessage(ctx, v, "live")
		a.liveMsgs++
	case *events.UndecryptableMessage:
		a.onUndecryptable(ctx, v)
	case *events.HistorySync:
		a.onHistory(ctx, v)
	case *events.Receipt:
		a.onReceipt(ctx, v)
	case *events.MarkChatAsRead:
		chat := a.normJID(ctx, v.JID)
		var lastTS int64
		if r := v.Action.GetMessageRange(); r != nil {
			lastTS = normTS(r.GetLastMessageTimestamp())
		}
		a.must(a.st.ApplyMarkChatAsRead(ctx, a.Name, chat, v.Action.GetRead(), lastTS, v.Timestamp.Unix()), "mark-read")
	case *events.Mute:
		until := int64(0)
		if v.Action.GetMuted() {
			until = normTS(v.Action.GetMuteEndTimestamp())
			if until == 0 {
				until = -1
			}
		}
		a.must(a.st.SetMute(ctx, a.Name, a.normJID(ctx, v.JID), until), "mute")
	case *events.Archive:
		a.must(a.st.SetArchived(ctx, a.Name, a.normJID(ctx, v.JID), v.Action.GetArchived()), "archive")
	case *events.DeleteForMe:
		a.must(a.st.MarkDeletedForMe(ctx, a.Name, a.normJID(ctx, v.ChatJID), v.MessageID, v.Timestamp.Unix()), "delete-for-me")
	case *events.PushName:
		a.renameDirect(ctx, v.JID)
	case *events.BusinessName:
		a.renameDirect(ctx, v.JID)
	case *events.Contact:
		a.renameDirect(ctx, v.JID)
	case *events.GroupInfo:
		if v.Name != nil {
			a.must(a.st.SetChatName(ctx, a.Name, v.JID.String(), v.Name.Name), "group-name")
		}
	case *events.Connected:
		a.setConnected(true)
		a.st.Event(ctx, a.Name, "connected", "")
		a.log.Printf("[%s] connected", a.Name)
		a.wakeMedia()
	case *events.Disconnected:
		a.setConnected(false)
		a.st.Event(ctx, a.Name, "disconnected", "")
		a.log.Printf("[%s] disconnected; whatsmeow reconnects with growing back-off", a.Name)
	case *events.KeepAliveTimeout:
		a.st.Event(ctx, a.Name, "keepalive-timeout", fmt.Sprintf("errors=%d", v.ErrorCount))
	case *events.KeepAliveRestored:
		a.st.Event(ctx, a.Name, "keepalive-restored", "")
	case *events.OfflineSyncCompleted:
		a.st.Event(ctx, a.Name, "offline-sync-completed", fmt.Sprintf("count=%d", v.Count))
	case *events.StreamReplaced:
		a.st.Event(ctx, a.Name, "stream-replaced", "another process used this session")
		a.log.Printf("[%s] stream replaced: another process connected with the same session", a.Name)
	case *events.TemporaryBan:
		a.st.Event(ctx, a.Name, "temporary-ban", v.String())
		a.log.Printf("[%s] TEMPORARY BAN reported by WhatsApp: %s", a.Name, v.String())
	case *events.ConnectFailure:
		a.st.Event(ctx, a.Name, "connect-failure", fmt.Sprintf("reason=%d", int(v.Reason)))
	case *events.ClientOutdated:
		a.st.Event(ctx, a.Name, "client-outdated", "update whatsmeow")
		a.log.Printf("[%s] WhatsApp says this client is outdated: update whatsmeow", a.Name)
	case *events.LoggedOut:
		a.setConnected(false)
		a.st.Event(ctx, a.Name, "logged-out", fmt.Sprintf("on_connect=%v reason=%d", v.OnConnect, int(v.Reason)))
		_ = a.st.MarkUnlinked(ctx, a.Name)
		a.log.Printf("[%s] LOGGED OUT: the device was unlinked from the phone; pair again to resume", a.Name)
	}
}

func (a *Account) setConnected(c bool) {
	a.mu.Lock()
	a.connected = c
	a.mu.Unlock()
}

func (a *Account) must(err error, what string) {
	if err != nil {
		a.log.Printf("[%s] store error (%s): %v", a.Name, what, err)
	}
}

// normJID returns the canonical form of a chat or user JID. WhatsApp is
// moving people from phone-number JIDs to LIDs, and an earlier import
// history uses LIDs for direct chats, so LID is the canonical form whenever
// the mapping is known.
func (a *Account) normJID(ctx context.Context, j types.JID) string {
	j = j.ToNonAD()
	if j.Server == types.DefaultUserServer && a.Client.Store.LIDs != nil {
		if lid, err := a.Client.Store.LIDs.GetLIDForPN(ctx, j); err == nil && !lid.IsEmpty() {
			return lid.ToNonAD().String()
		}
	}
	return j.String()
}

func (a *Account) chatJID(ctx context.Context, info *types.MessageInfo) string {
	chat := info.Chat.ToNonAD()
	if !info.IsGroup && chat.Server == types.DefaultUserServer {
		alt := info.SenderAlt
		if info.IsFromMe {
			alt = info.RecipientAlt
		}
		if alt.Server == types.HiddenUserServer {
			return alt.ToNonAD().String()
		}
	}
	return a.normJID(ctx, chat)
}

func (a *Account) onMessage(ctx context.Context, evt *events.Message, source string) {
	info := &evt.Info
	if info.Chat.IsEmpty() || info.ID == "" {
		return
	}
	p := msgparse.Parse(evt.Message)
	if p.Skip {
		return
	}
	chat := a.chatJID(ctx, info)
	ts := info.Timestamp.Unix()
	switch p.Kind {
	case "revoke":
		a.must(a.st.ApplyRevoke(ctx, a.Name, chat, p.RevokeID, ts), "revoke")
		return
	case "edit":
		a.must(a.st.ApplyEdit(ctx, a.Name, chat, p.EditID, ts, p.Body), "edit")
		return
	}
	replyTo := p.ReplyToID
	if p.Kind == "reaction" {
		replyTo = p.ReactionTo
	}
	m := &logstore.Message{
		Account:    a.Name,
		ChatJID:    chat,
		MsgID:      info.ID,
		SenderJID:  a.normJID(ctx, info.Sender),
		SenderName: info.PushName,
		IsGroup:    info.IsGroup,
		FromMe:     info.IsFromMe,
		TS:         ts,
		Kind:       p.Kind,
		Body:       p.Body,
		ReplyToID:  replyTo,
		QuotedText: p.QuotedText,
		Mime:       p.Mime,
		FileName:   p.FileName,
		Source:     source,
	}
	if p.Media != nil {
		m.MediaStatus = "pending"
	}
	res, err := a.st.UpsertMessage(ctx, m)
	if err != nil {
		a.must(err, "message")
		return
	}
	if info.IsGroup {
		a.lookupGroupName(ctx, info.Chat.ToNonAD(), chat)
	} else if _, done := a.named.LoadOrStore(chat, struct{}{}); !done {
		// First message from this chat since the bridge started: make sure
		// it carries the saved contact name if the owner has one.
		a.renameChat(ctx, chat)
	}
	if p.Media != nil && res != logstore.Unchanged {
		a.queueMedia(ctx, chat, info.ID, p)
	}
}

func (a *Account) onUndecryptable(ctx context.Context, v *events.UndecryptableMessage) {
	info := &v.Info
	chat := a.chatJID(ctx, info)
	reason := "undecryptable"
	if v.IsUnavailable {
		reason = "unavailable"
	}
	if v.UnavailableType != "" {
		reason += ": " + string(v.UnavailableType)
	}
	_, err := a.st.UpsertMessage(ctx, &logstore.Message{
		Account: a.Name, ChatJID: chat, MsgID: info.ID,
		SenderJID: a.normJID(ctx, info.Sender), SenderName: info.PushName,
		IsGroup: info.IsGroup, FromMe: info.IsFromMe, TS: info.Timestamp.Unix(),
		Kind: "undecryptable", Body: "", MediaStatus: reason, Source: "live",
	})
	a.must(err, "undecryptable")
	a.st.Event(ctx, a.Name, "undecryptable", reason)
}

func (a *Account) onHistory(ctx context.Context, v *events.HistorySync) {
	data := v.Data
	if data == nil {
		return
	}
	onDemand := data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND
	a.noteHistory(onDemand)
	convs := data.GetConversations()
	var msgs, failed int
	for _, conv := range convs {
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			failed++
			continue
		}
		for _, hm := range conv.GetMessages() {
			evt, err := a.Client.ParseWebMessage(chatJID, hm.GetMessage())
			if err != nil {
				failed++
				continue
			}
			a.onMessage(ctx, evt, "history")
			msgs++
		}
		if onDemand {
			// Older messages only: the chat's current state (unread count,
			// mute, archive) in an on-demand chunk is not to be trusted.
			continue
		}
		name := conv.GetName()
		if name == "" {
			name = conv.GetDisplayName()
		}
		muted := int64(conv.GetMuteEndTime())
		if muted != 0 {
			muted = normTS(muted)
		}
		a.must(a.st.ApplyHistoryChat(ctx, logstore.HistoryChat{
			Account:      a.Name,
			ChatJID:      a.normJID(ctx, chatJID),
			Name:         name,
			UnreadCount:  int64(conv.GetUnreadCount()),
			MarkedUnread: conv.GetMarkedAsUnread(),
			MutedUntil:   muted,
			Archived:     conv.GetArchived(),
		}), "history-chat")
	}
	a.historyMsgs += int64(msgs)
	detail := fmt.Sprintf("type=%s chunk=%d progress=%d chats=%d messages=%d unparsed=%d",
		data.GetSyncType().String(), data.GetChunkOrder(), data.GetProgress(), len(convs), msgs, failed)
	// Backfill answers are logged apart, so "history-quiet" (wait before a
	// restart) only waits for the first sync; a backfill answer lost in a
	// restart is simply asked for again.
	kind := "history-sync"
	if onDemand {
		kind = "history-backfill"
	}
	a.st.Event(ctx, a.Name, kind, detail)
	a.log.Printf("[%s] history sync: %s (total so far %d)", a.Name, detail, a.historyMsgs)
}

func (a *Account) onReceipt(ctx context.Context, v *events.Receipt) {
	// Only receipts from the owner's own devices matter: they say what they have
	// read. Receipts from contacts (them reading the owner) are ignored.
	if !v.IsFromMe {
		return
	}
	switch v.Type {
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf, types.ReceiptTypePlayed:
	default:
		return
	}
	ids := make([]string, 0, len(v.MessageIDs))
	for _, id := range v.MessageIDs {
		ids = append(ids, string(id))
	}
	chat := a.normJID(ctx, v.Chat)
	a.must(a.st.MarkReadByIDs(ctx, a.Name, chat, ids, v.Timestamp.Unix(), string(v.Type)), "receipt")
}

// lookupGroupName asks the server for a group's subject once, if the log has
// no name for it yet. This is a metadata query to WhatsApp's servers; group
// members are not told about it.
func (a *Account) lookupGroupName(ctx context.Context, group types.JID, key string) {
	if _, done := a.groupNames.LoadOrStore(key, struct{}{}); done {
		return
	}
	cs, err := a.st.Chat(ctx, a.Name, key, false)
	if err == nil && cs != nil && cs.Name != "" {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		gi, err := a.Client.GetGroupInfo(c, group)
		if err != nil || gi == nil {
			return
		}
		a.must(a.st.SetChatName(c, a.Name, key, gi.Name), "group-name")
	}()
}

// ---- chat names --------------------------------------------------------------

// OwnNames are the names the owner goes by on this account (push name and
// business name), which must never become the name of someone else's chat.
func (a *Account) OwnNames() []string {
	var out []string
	for _, n := range []string{a.Client.Store.PushName, a.Client.Store.BusinessName} {
		if strings.TrimSpace(n) != "" {
			out = append(out, n)
		}
	}
	return out
}

// LookupName is what this account's WhatsApp session knows about the other
// person in a direct chat: the name the owner saved for them, a push or business
// name it has cached, and their phone number. It only reads the local
// session store; nothing is asked of WhatsApp's servers.
func (a *Account) LookupName(ctx context.Context, chat string) (contact, push, phone string) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return
	}
	var ids []types.JID
	ids = append(ids, jid)
	switch jid.Server {
	case types.HiddenUserServer:
		if a.Client.Store.LIDs != nil {
			if pn, err := a.Client.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
				ids = append(ids, pn.ToNonAD())
				phone = "+" + pn.User
			}
		}
	case types.DefaultUserServer:
		phone = "+" + jid.User
		if a.Client.Store.LIDs != nil {
			if lid, err := a.Client.Store.LIDs.GetLIDForPN(ctx, jid); err == nil && !lid.IsEmpty() {
				ids = append(ids, lid.ToNonAD())
			}
		}
	}
	if a.Client.Store.Contacts == nil {
		return
	}
	for _, id := range ids {
		ci, err := a.Client.Store.Contacts.GetContact(ctx, id)
		if err != nil || !ci.Found {
			continue
		}
		if contact == "" {
			contact = firstNonEmpty(ci.FullName, ci.FirstName)
		}
		if push == "" {
			push = firstNonEmpty(ci.PushName, ci.BusinessName)
		}
	}
	return
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// renameDirect re-reads the name of a direct chat after WhatsApp told the
// bridge about a contact or push name change.
func (a *Account) renameDirect(ctx context.Context, j types.JID) {
	if j.IsEmpty() || (j.Server != types.HiddenUserServer && j.Server != types.DefaultUserServer) {
		return
	}
	a.renameChat(ctx, a.normJID(ctx, j))
}

func (a *Account) renameChat(ctx context.Context, chat string) {
	contact, push, phone := a.LookupName(ctx, chat)
	switch {
	case contact != "":
		a.must(a.st.SetDirectName(ctx, a.Name, chat, contact, logstore.NameContact), "chat-name")
	case push != "":
		a.must(a.st.SetDirectName(ctx, a.Name, chat, push, logstore.NamePushName), "chat-name")
	case phone != "":
		a.must(a.st.SetDirectName(ctx, a.Name, chat, phone, logstore.NamePhone), "chat-name")
	}
}

// BackfillNames renames every direct chat of this account (startup).
func (a *Account) BackfillNames(ctx context.Context) {
	n, err := a.st.BackfillDirectNames(ctx, a.Name, a.LookupName)
	if err != nil {
		a.must(err, "name-backfill")
		return
	}
	a.st.Event(ctx, a.Name, "names-backfilled", fmt.Sprintf("changed=%d", n))
	a.log.Printf("[%s] chat names refreshed: %d changed", a.Name, n)
}

// normTS turns WhatsApp timestamps (seconds or milliseconds) into seconds.
// -1 stays -1 (muted forever).
func normTS(v int64) int64 {
	if v == -1 {
		return -1
	}
	if v > 100_000_000_000 {
		return v / 1000
	}
	return v
}

// ---- media -----------------------------------------------------------------

func (a *Account) queueMedia(ctx context.Context, chat, msgID string, p msgparse.Parsed) {
	if a.cfg.MaxMediaBytes > 0 && p.FileSize > a.cfg.MaxMediaBytes {
		a.must(a.st.SetMediaResult(ctx, a.Name, chat, msgID, "", p.FileSize, "",
			fmt.Sprintf("skipped: larger than %d MB", a.cfg.MaxMediaBytes>>20)), "media-skip")
		return
	}
	data, err := proto.Marshal(p.Media)
	if err != nil {
		a.must(err, "media-marshal")
		return
	}
	a.must(a.st.QueueMedia(ctx, logstore.MediaJob{Account: a.Name, ChatJID: chat, MsgID: msgID, Kind: p.MediaKind, Proto: data}), "media-queue")
	a.wakeMedia()
}

func (a *Account) wakeMedia() {
	select {
	case a.mediaWake <- struct{}{}:
	default:
	}
}

// RunMedia downloads queued attachments one at a time until ctx ends. Media
// comes from WhatsApp's CDN over HTTPS: a passive fetch that tells nobody.
// Expired media is recorded as failed, never re-requested from the sender.
func (a *Account) RunMedia(ctx context.Context) {
	tick := time.NewTicker(60 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.mediaWake:
		case <-tick.C:
		}
		for ctx.Err() == nil && a.Client.IsLoggedIn() {
			jobs, err := a.st.NextMediaJobs(ctx, a.Name, 20)
			if err != nil {
				a.must(err, "media-jobs")
				break
			}
			if len(jobs) == 0 {
				break
			}
			for _, j := range jobs {
				if ctx.Err() != nil {
					return
				}
				a.downloadOne(ctx, j)
				time.Sleep(400 * time.Millisecond)
			}
		}
	}
}

var permanentMediaErrors = []error{
	whatsmeow.ErrMediaDownloadFailedWith403,
	whatsmeow.ErrMediaDownloadFailedWith404,
	whatsmeow.ErrMediaDownloadFailedWith410,
	whatsmeow.ErrNoURLPresent,
	whatsmeow.ErrInvalidMediaHMAC,
	whatsmeow.ErrInvalidMediaEncSHA256,
	whatsmeow.ErrUnknownMediaType,
	whatsmeow.ErrNothingDownloadableFound,
	whatsmeow.ErrFileLengthMismatch,
	whatsmeow.ErrTooShortFile,
}

func (a *Account) downloadOne(ctx context.Context, j logstore.MediaJob) {
	msg, err := msgparse.DecodeMedia(j.Kind, j.Proto)
	if err != nil {
		a.giveUp(ctx, j, err)
		return
	}
	dl, ok := msg.(whatsmeow.DownloadableMessage)
	if !ok {
		a.giveUp(ctx, j, errors.New("not downloadable"))
		return
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Minute)
	data, err := a.Client.Download(c, dl)
	cancel()
	if err != nil {
		permanent := false
		for _, pe := range permanentMediaErrors {
			if errors.Is(err, pe) {
				permanent = true
			}
		}
		if permanent || j.Attempts >= 5 {
			a.giveUp(ctx, j, err)
			return
		}
		delay := int64(60) << j.Attempts // 1, 2, 4, 8, 16 minutes
		a.must(a.st.RetryMediaJob(ctx, j, err.Error(), delay), "media-retry")
		return
	}
	info, err := a.st.MediaInfo(ctx, j.Account, j.ChatJID, j.MsgID)
	if err != nil {
		a.must(err, "media-info")
		return
	}
	path := a.mediaPath(j, info)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		a.must(err, "media-mkdir")
		return
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		a.must(err, "media-write")
		return
	}
	sum := sha256.Sum256(data)
	a.must(a.st.SetMediaResult(ctx, j.Account, j.ChatJID, j.MsgID, path, int64(len(data)), hex.EncodeToString(sum[:]), "saved"), "media-saved")
	a.must(a.st.FinishMediaJob(ctx, j), "media-finish")
}

func (a *Account) giveUp(ctx context.Context, j logstore.MediaJob, err error) {
	a.must(a.st.SetMediaResult(ctx, j.Account, j.ChatJID, j.MsgID, "", 0, "", "failed: "+err.Error()), "media-failed")
	a.must(a.st.FinishMediaJob(ctx, j), "media-finish")
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (a *Account) mediaPath(j logstore.MediaJob, info logstore.MediaInfo) string {
	month := time.Unix(info.TS, 0).UTC().Format("2006-01")
	ext := filepath.Ext(info.FileName)
	if ext == "" && info.Mime != "" {
		base := strings.SplitN(info.Mime, ";", 2)[0]
		if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
			ext = exts[len(exts)-1]
		}
	}
	name := unsafeName.ReplaceAllString(j.MsgID, "_")
	if info.FileName != "" {
		stem := strings.TrimSuffix(filepath.Base(info.FileName), filepath.Ext(info.FileName))
		stem = unsafeName.ReplaceAllString(stem, "_")
		if len(stem) > 60 {
			stem = stem[:60]
		}
		if stem != "" {
			name += "_" + stem
		}
	}
	return filepath.Join(a.cfg.MediaDir(), a.Name, j.Kind, month, name+unsafeName.ReplaceAllString(ext, ""))
}
