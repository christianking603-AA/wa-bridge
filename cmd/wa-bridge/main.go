// Command wa-bridge logs the owner's two WhatsApp accounts (personal and work)
// as linked devices. Version 2 adds one way to send: a plain-text message
// the owner asked for and approved in Claude, through internal/sender. Nothing
// is ever sent on a schedule or by itself.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"wabridge/internal/bridge"
	"wabridge/internal/export"
	"wabridge/internal/mcpserver"
	"wabridge/internal/sender"
	logstore "wabridge/internal/store"
)

// Accounts the bridge knows about.
var knownAccounts = []string{"personal", "work"}

const usage = `wa-bridge: WhatsApp log for the owner's personal and work accounts, with sending only on their approval.

Commands:
  run                         connect every linked account and log (the service runs this)
  pair --account NAME         link an account by QR code (personal or work)
  status                      accounts, connection health, counts, recent events
  unanswered [--since T] [--account NAME] [--groups] [--muted] [--unread-only] [--preview] [--json]
                              chats whose latest incoming message has no reply after it
  chat --account NAME --jid JID [--json]
                              read and reply state of one chat
  mcp [--listen 127.0.0.1:8710]
                              read-only connector for Claude (MCP over HTTP, bearer token)
  mcp-token                   make a new connector token (prints it once; the old one stops working)
  send-mcp [--listen 127.0.0.1:8711]
                              send connector for Claude: one tool, each message approved by the owner
  send-token                  make a new send connector token (separate from the read token)
  sending on|off|status       the sending switch (off until the owner turns it on) and the latest send requests
  sending new-chats on|off    the second switch, for first messages to new numbers and new groups (off by default)
  backfill on|off|status|restart
                              ask your own phone for older history, chat by chat (off by default)
  import-export --account NAME --chat JID FILE.zip|FILE.txt [--me "Your Name"]
                              add a chat's "Export chat" file from the phone to the log
  swap-accounts --yes         repair a swapped pairing (personal device was really work, and back);
                              bridge must be stopped first
  media-worker [--threads 6] [--whisper DIR]
                              offline worker: transcribes voice notes, audio and video, reads
                              documents, makes preview pictures (the media service runs this)
  media-redo failed|waiting|all
                              have the media worker handle those attachments again
  history-quiet [--minutes 10]
                              exit 0 when no history sync has arrived for that long (safe to restart)

Common flags:
  --data DIR                  data folder (default $WA_BRIDGE_DATA or /var/lib/wa-bridge)

T is a duration back from now (24h, 90m), a date (2026-12-14), an RFC 3339 time, or unix seconds.
`

func main() {
	syscall.Umask(0o077)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "run":
		err = cmdRun(args)
	case "pair":
		err = cmdPair(args)
	case "status":
		err = cmdStatus(args)
	case "unanswered":
		err = cmdUnanswered(args)
	case "chat":
		err = cmdChat(args)
	case "mcp":
		err = cmdMCP(args)
	case "mcp-token":
		err = cmdMCPToken(args)
	case "backfill":
		err = cmdBackfill(args)
	case "import-export":
		err = cmdImportExport(args)
	case "history-quiet":
		err = cmdHistoryQuiet(args)
	case "send-mcp":
		err = cmdSendMCP(args)
	case "send-token":
		err = cmdSendToken(args)
	case "sending":
		err = cmdSending(args)
	case "swap-accounts":
		err = cmdSwapAccounts(args)
	case "media-worker":
		err = cmdMediaWorker(args)
	case "media-redo":
		err = cmdMediaRedo(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type common struct {
	data     string
	maxMedia int
}

func (c *common) register(fs *flag.FlagSet) {
	def := os.Getenv("WA_BRIDGE_DATA")
	if def == "" {
		def = "/var/lib/wa-bridge"
	}
	fs.StringVar(&c.data, "data", def, "data folder")
	fs.IntVar(&c.maxMedia, "max-media-mb", 250, "largest attachment to download, in MB")
}

func (c *common) cfg() bridge.Config {
	return bridge.Config{DataDir: c.data, MaxMediaBytes: int64(c.maxMedia) << 20}
}

// checkPrivate refuses to run as root, as a user other than wabridge (unless
// WA_BRIDGE_ALLOW_ANY_USER=1, for tests), or with a data folder anyone else
// can read.
func checkPrivate(dir string) error {
	if os.Geteuid() == 0 {
		return errors.New("do not run as root; use: sudo -u wabridge wa-bridge ...")
	}
	if os.Getenv("WA_BRIDGE_ALLOW_ANY_USER") != "1" {
		if u, err := user.Current(); err != nil || (u.Username != "wabridge" && u.Username != "_wabridge") {
			return errors.New("run this as the wabridge user: sudo -u wabridge wa-bridge ...")
		}
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("data folder: %w (is the encrypted volume mounted?)", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("data folder %s is readable by other users (mode %o); it must be 0700", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("data folder %s is not owned by this user", dir)
	}
	for _, sub := range []string{"session", "db", "media", "run", "mcp", "sock"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	return nil
}

func openStores(ctx context.Context, c *common) (*logstore.Store, error) {
	if err := checkPrivate(c.data); err != nil {
		return nil, err
	}
	return logstore.Open(ctx, c.cfg().LogDBPath())
}

func validAccount(name string) error {
	for _, a := range knownAccounts {
		if a == name {
			return nil
		}
	}
	return fmt.Errorf("account must be one of %s", strings.Join(knownAccounts, ", "))
}

// ---- run -------------------------------------------------------------------

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var c common
	c.register(fs)
	outbox := fs.String("outbox", "/srv/wa-bridge-outbox", "send-out folder: files the owner puts here can be sent after they approve each one")
	fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lg := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)

	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	bridge.ConfigureDevice()
	container, err := bridge.OpenSessions(ctx, c.cfg())
	if err != nil {
		return err
	}
	accs, err := st.Accounts(ctx)
	if err != nil {
		return err
	}
	var running []*bridge.Account
	for _, a := range accs {
		if a.JID == "" || a.UnlinkedAt != 0 {
			lg.Printf("[%s] not linked; skipping (pair it first)", a.Name)
			continue
		}
		jid, err := types.ParseJID(a.JID)
		if err != nil {
			return fmt.Errorf("%s: bad jid: %w", a.Name, err)
		}
		dev, err := container.GetDevice(ctx, jid)
		if err != nil {
			return err
		}
		if dev == nil {
			lg.Printf("[%s] session missing from the session store; pair it again", a.Name)
			st.Event(ctx, a.Name, "session-missing", "")
			continue
		}
		running = append(running, bridge.NewAccount(a.Name, dev, c.cfg(), st, lg))
	}
	if len(running) == 0 {
		return errors.New("no linked accounts; run: sudo -u wabridge wa-bridge pair --account personal")
	}
	// Chat names: the owner's own names never name someone else's chat; then
	// every direct chat is renamed from the saved contacts, push names and
	// numbers in the session store.
	for _, a := range running {
		if err := st.AddOwnNames(ctx, a.OwnNames()...); err != nil {
			lg.Printf("[%s] own names: %v", a.Name, err)
		}
	}
	for _, a := range running {
		a.BackfillNames(ctx)
	}
	var wg sync.WaitGroup
	for _, a := range running {
		if err := a.Client.ConnectContext(ctx); err != nil {
			// whatsmeow keeps retrying on its own with growing back-off.
			lg.Printf("[%s] first connect failed: %v", a.Name, err)
			st.Event(ctx, a.Name, "connect-error", err.Error())
		}
		wg.Add(1)
		go func(a *bridge.Account) { defer wg.Done(); a.RunMedia(ctx) }(a)
		wg.Add(1)
		go func(a *bridge.Account) { defer wg.Done(); a.RunBackfill(ctx) }(a)
	}
	// Version 2: the send socket. Every check runs in sender.Send; with the
	// switch off (the default) every request is refused.
	clients := map[string]*whatsmeow.Client{}
	for _, a := range running {
		clients[a.Name] = a.Client
	}
	snd := &sender.Sender{Store: st, Transport: &sender.WhatsApp{Clients: clients}, Policy: sender.DefaultPolicy(),
		Accounts: knownAccounts, Log: lg, OutboxDir: *outbox, DataDir: c.data}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := sender.Serve(ctx, sendSocket(c.data), snd, lg); err != nil {
			lg.Printf("[sender] socket: %v (sending unavailable)", err)
		}
	}()
	on, _ := st.SendingEnabled(ctx)
	st.Event(ctx, "", "started", fmt.Sprintf("accounts=%d sending=%v", len(running), on))
	lg.Printf("running with %d account(s); sending switch on=%v (sends only on the owner's approved requests)", len(running), on)

	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	writeHealth(c.data, running)
	for {
		select {
		case <-ctx.Done():
			lg.Printf("stopping")
			for _, a := range running {
				a.Client.Disconnect()
			}
			wg.Wait()
			st.Event(context.Background(), "", "stopped", "")
			writeHealth(c.data, running)
			return nil
		case <-tick.C:
			writeHealth(c.data, running)
		}
	}
}

func writeHealth(dir string, accs []*bridge.Account) {
	var out struct {
		Updated  time.Time       `json:"updated"`
		Accounts []bridge.Status `json:"accounts"`
	}
	out.Updated = time.Now().UTC()
	for _, a := range accs {
		out.Accounts = append(out.Accounts, a.Status())
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	tmp := filepath.Join(dir, "run", "health.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, "run", "health.json"))
	}
}

// ---- pair ------------------------------------------------------------------

func cmdPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	var c common
	c.register(fs)
	name := fs.String("account", "", "personal or work")
	stay := fs.Duration("stay", 10*time.Minute, "keep logging this long after linking, to receive the first history sync")
	fs.Parse(args)
	if err := validAccount(*name); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lg := log.New(os.Stdout, "", log.LstdFlags)

	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	accs, err := st.Accounts(ctx)
	if err != nil {
		return err
	}
	otherJIDs := map[string]string{}
	for _, a := range accs {
		if a.Name == *name && a.JID != "" && a.UnlinkedAt == 0 {
			return fmt.Errorf("%s is already linked; to relink, first remove %q under Linked devices on that phone", *name, bridge.DeviceName)
		}
		if a.JID != "" {
			otherJIDs[userPart(a.JID)] = a.Name
		}
	}
	bridge.ConfigureDevice()
	container, err := bridge.OpenSessions(ctx, c.cfg())
	if err != nil {
		return err
	}
	acc := bridge.NewAccount(*name, container.NewDevice(), c.cfg(), st, lg)
	qr, err := acc.Client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := acc.Client.ConnectContext(ctx); err != nil {
		return err
	}
	fmt.Printf("\nLink the owner's %s WhatsApp: on that phone open WhatsApp, Settings, Linked devices, Link a device, and scan:\n\n", *name)
	linked := false
	for item := range qr {
		switch {
		case item.Event == whatsmeow.QRChannelEventCode:
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
			fmt.Printf("\n(code refreshes in %s)\n\n", item.Timeout.Round(time.Second))
		case item == whatsmeow.QRChannelSuccess:
			linked = true
		case item.Event == whatsmeow.QRChannelEventError:
			return fmt.Errorf("pairing failed: %v", item.Error)
		default:
			return fmt.Errorf("pairing ended: %s", item.Event)
		}
		if linked {
			break
		}
	}
	if !linked {
		return errors.New("pairing did not complete")
	}
	jid := acc.Client.Store.ID
	if jid == nil {
		return errors.New("pairing reported success but no device id was stored")
	}
	user := jid.User
	if other, dup := otherJIDs[user]; dup && other != *name {
		fmt.Printf("\nWARNING: this is the same number already linked as %q. Wrong phone? Remove %q from Linked devices on that phone, then pair again.\n", other, bridge.DeviceName)
	}
	if err := st.LinkAccount(ctx, *name, jid.String(), acc.Client.Store.BusinessName, acc.Client.Store.Platform); err != nil {
		return err
	}
	st.Event(ctx, *name, "paired", "")
	fmt.Printf("\nLinked %s: number ending %s%s.\n", *name, tail(user, 4), bizSuffix(acc.Client.Store.BusinessName))
	fmt.Printf("Keeping the connection open for %s to receive history. Ctrl-C stops early; the service picks up the rest.\n", *stay)
	fmt.Println("Now check that the owner's phone still shows notifications for new messages.")

	mctx, cancel := context.WithTimeout(ctx, *stay)
	defer cancel()
	go acc.RunMedia(mctx)
	<-mctx.Done()
	acc.Client.Disconnect()
	return nil
}

func userPart(jid string) string {
	j, err := types.ParseJID(jid)
	if err != nil {
		return jid
	}
	return j.User
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func bizSuffix(b string) string {
	if b == "" {
		return ""
	}
	return " (business: " + b + ")"
}

// ---- status ----------------------------------------------------------------

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	accs, err := st.Accounts(ctx)
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(filepath.Join(c.data, "run", "health.json")); err == nil {
		fmt.Printf("Health file:\n%s\n\n", b)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ACCOUNT\tLINKED\tNUMBER\tMESSAGES\tLIVE\tHISTORY\tIMPORTED\tCHATS\tMEDIA PENDING")
	for _, name := range knownAccounts {
		var a logstore.Account
		for _, x := range accs {
			if x.Name == name {
				a = x
			}
		}
		linked := "no"
		if a.JID != "" && a.UnlinkedAt == 0 {
			linked = time.Unix(a.LinkedAt, 0).Format("2006-01-02")
		} else if a.UnlinkedAt != 0 {
			linked = "UNLINKED " + time.Unix(a.UnlinkedAt, 0).Format("2006-01-02")
		}
		var total, live, hist, imp, chats, pending int
		st.DB.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(source='live'),0), coalesce(sum(source='history'),0), coalesce(sum(imported),0)
			FROM messages WHERE account = ?`, name).Scan(&total, &live, &hist, &imp)
		st.DB.QueryRowContext(ctx, `SELECT count(*) FROM chats WHERE account = ?`, name).Scan(&chats)
		st.DB.QueryRowContext(ctx, `SELECT count(*) FROM media_jobs WHERE account = ?`, name).Scan(&pending)
		fmt.Fprintf(w, "%s\t%s\t...%s\t%d\t%d\t%d\t%d\t%d\t%d\n", name, linked, tail(userPart(a.JID), 4), total, live, hist, imp, chats, pending)
	}
	w.Flush()
	fmt.Println("\nRecent events:")
	rows, err := st.DB.QueryContext(ctx, `SELECT ts, coalesce(account,''), kind, coalesce(detail,'') FROM events ORDER BY id DESC LIMIT 15`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		var acc, kind, detail string
		rows.Scan(&ts, &acc, &kind, &detail)
		fmt.Printf("  %s  %-8s %-22s %s\n", time.Unix(ts, 0).Format("2006-01-02 15:04"), acc, kind, detail)
	}
	return nil
}

// ---- unanswered / chat -------------------------------------------------------

func cmdUnanswered(args []string) error {
	fs := flag.NewFlagSet("unanswered", flag.ExitOnError)
	var c common
	c.register(fs)
	since := fs.String("since", "24h", "only chats with an incoming message at or after this time")
	account := fs.String("account", "", "personal or work (default both)")
	groups := fs.Bool("groups", false, "include group chats")
	muted := fs.Bool("muted", false, "include muted chats")
	unread := fs.Bool("unread-only", false, "only chats the owner has not read on their phone")
	preview := fs.Bool("preview", false, "show the latest incoming text")
	asJSON := fs.Bool("json", false, "JSON output")
	fs.Parse(args)
	t, err := parseSince(*since, time.Now())
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	q := logstore.UnansweredQuery{Since: t.Unix(), IncludeGroups: *groups, IncludeMuted: *muted, OnlyUnread: *unread, WithPreview: *preview}
	if *account != "" {
		if err := validAccount(*account); err != nil {
			return err
		}
		q.Accounts = []string{*account}
	}
	list, err := st.Unanswered(ctx, q)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	}
	if len(list) == 0 {
		fmt.Printf("No unanswered chats since %s.\n", t.Format("2006-01-02 15:04"))
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ACCOUNT\tCHAT\tLAST IN\tWAITING\tREAD ON PHONE\tLAST REPLY")
	for _, s := range list {
		read := "no"
		if s.Read {
			read = "yes"
		} else if !s.ReadKnown {
			read = "unknown"
		}
		lastOut := "never"
		if s.LastOutTS > 0 {
			lastOut = time.Unix(s.LastOutTS, 0).Format("01-02 15:04")
		}
		name := s.Name
		if name == "" {
			name = s.ChatJID
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", s.Account, name, time.Unix(s.LastInTS, 0).Format("01-02 15:04"), s.Waiting, read, lastOut)
		if *preview && s.Preview != "" {
			fmt.Fprintf(w, "\t  %s\t\t\t\t\n", oneLine(s.Preview, 90))
		}
	}
	return w.Flush()
}

func cmdChat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ExitOnError)
	var c common
	c.register(fs)
	account := fs.String("account", "", "personal or work")
	jid := fs.String("jid", "", "chat JID")
	fs.Parse(args)
	if err := validAccount(*account); err != nil {
		return err
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	cs, err := st.Chat(ctx, *account, *jid, true)
	if err != nil {
		return err
	}
	if cs == nil {
		return errors.New("no such chat in the log")
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(cs)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// parseSince accepts a duration back from now, a date, an RFC 3339 time or unix seconds.
func parseSince(v string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(v); err == nil {
		return now.Add(-d), nil
	}
	if strings.HasSuffix(v, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(v, "d")); err == nil {
			return now.AddDate(0, 0, -n), nil
		}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, time.Local); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot read --since %q", v)
}

// ---- connector -----------------------------------------------------------------

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	var c common
	c.register(fs)
	listen := fs.String("listen", "127.0.0.1:8710", "address to listen on (loopback only; a tunnel publishes it)")
	fs.Parse(args)
	if !strings.HasPrefix(*listen, "127.0.0.1:") && !strings.HasPrefix(*listen, "[::1]:") {
		return errors.New("listen on loopback only; publish it through a tunnel, see docs/connecting-claude.md")
	}
	// The connector's unit makes the session folder inaccessible, so it only
	// checks what it uses.
	if os.Geteuid() == 0 {
		return errors.New("do not run as root")
	}
	if fi, err := os.Stat(c.data); err != nil || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("data folder %s missing or not private", c.data)
	}
	hash, err := mcpserver.LoadTokenHash(filepath.Join(c.data, "mcp", "token.sha256"))
	if err != nil {
		return fmt.Errorf("no connector token yet (run: sudo -u wabridge wa-bridge mcp-token): %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := logstore.OpenReadOnly(ctx, c.cfg().LogDBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	lg := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)
	srv := &mcpserver.Server{Store: st, TokenHash: hash, HealthFile: filepath.Join(c.data, "run", "health.json"), Log: lg, DataDir: c.data}
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	lg.Printf("connector listening on %s (read-only)", *listen)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func cmdMCPToken(args []string) error {
	fs := flag.NewFlagSet("mcp-token", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	if err := checkPrivate(c.data); err != nil {
		return err
	}
	tok, hash, err := mcpserver.NewToken()
	if err != nil {
		return err
	}
	p := filepath.Join(c.data, "mcp", "token.sha256")
	if err := os.WriteFile(p+".tmp", []byte(hash+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	fmt.Println("New connector token (shown once; only its hash is stored):")
	fmt.Println()
	fmt.Println("  " + tok)
	fmt.Println()
	fmt.Println("In Claude: Settings, Connectors, Add custom connector. URL: https://<your address>/mcp (see docs/connecting-claude.md)")
	fmt.Println("Authentication: request header, Authorization: Bearer, and paste the token.")
	fmt.Println("Restart the connector to use it: sudo systemctl restart wa-bridge-mcp")
	return nil
}

func cmdHistoryQuiet(args []string) error {
	fs := flag.NewFlagSet("history-quiet", flag.ExitOnError)
	var c common
	c.register(fs)
	minutes := fs.Int("minutes", 10, "quiet period")
	fs.Parse(args)
	ctx := context.Background()
	st, err := logstore.OpenReadOnly(ctx, c.cfg().LogDBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	last, err := st.LastHistorySync(ctx)
	if err != nil {
		return err
	}
	age := time.Since(time.Unix(last, 0))
	if last > 0 && age < time.Duration(*minutes)*time.Minute {
		fmt.Printf("history sync still arriving (last chunk %s ago)\n", age.Round(time.Second))
		os.Exit(3)
	}
	if last == 0 {
		fmt.Println("no history sync recorded")
	} else {
		fmt.Printf("quiet: last history chunk %s ago\n", age.Round(time.Second))
	}
	return nil
}

// ---- version 2: sending ------------------------------------------------------

func sendSocket(data string) string { return filepath.Join(data, "sock", "send.sock") }

func cmdSendMCP(args []string) error {
	fs := flag.NewFlagSet("send-mcp", flag.ExitOnError)
	var c common
	c.register(fs)
	listen := fs.String("listen", "127.0.0.1:8711", "address to listen on (loopback only; a tunnel publishes it)")
	fs.Parse(args)
	if !strings.HasPrefix(*listen, "127.0.0.1:") && !strings.HasPrefix(*listen, "[::1]:") {
		return errors.New("listen on loopback only; publish it through a tunnel, see docs/connecting-claude.md")
	}
	if os.Geteuid() == 0 {
		return errors.New("do not run as root")
	}
	if fi, err := os.Stat(c.data); err != nil || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("data folder %s missing or not private", c.data)
	}
	hash, err := mcpserver.LoadTokenHash(filepath.Join(c.data, "mcp", "send-token.sha256"))
	if err != nil {
		return fmt.Errorf("no send token yet (run: sudo -u wabridge wa-bridge send-token): %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lg := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)
	sock := sendSocket(c.data)
	srv := &mcpserver.Server{TokenHash: hash, Log: lg, Send: func(ctx context.Context, r sender.Request) (sender.Result, error) {
		return sender.Call(ctx, sock, r)
	}}
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 6 * time.Minute, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	lg.Printf("send connector listening on %s", *listen)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func cmdSendToken(args []string) error {
	fs := flag.NewFlagSet("send-token", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	if err := checkPrivate(c.data); err != nil {
		return err
	}
	tok, hash, err := mcpserver.NewToken()
	if err != nil {
		return err
	}
	tok = "wasend_" + strings.TrimPrefix(tok, "wab_")
	hash = sha256Hex(tok)
	p := filepath.Join(c.data, "mcp", "send-token.sha256")
	if err := os.WriteFile(p+".tmp", []byte(hash+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	fmt.Println("New SEND connector token (shown once; only its hash is stored):")
	fmt.Println()
	fmt.Println("  " + tok)
	fmt.Println()
	fmt.Println("In Claude: Settings, Connectors, Add custom connector, named for example \"WhatsApp send\".")
	fmt.Println("URL: https://<your address>/send (see docs/connecting-claude.md)")
	fmt.Println("Authentication: request header, Authorization: Bearer, and paste the token.")
	fmt.Println("Then set the tools whatsapp_send_message and whatsapp_send_file to ask before every use (never always allow).")
	fmt.Println("Restart the send connector to use it: sudo systemctl restart wa-bridge-send")
	return nil
}

func cmdSending(args []string) error {
	fs := flag.NewFlagSet("sending", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	what := "status"
	if fs.NArg() > 0 {
		what = fs.Arg(0)
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	switch what {
	case "on", "off":
		if err := st.SetSending(ctx, what == "on"); err != nil {
			return err
		}
		st.Event(ctx, "", "sending-"+what, "")
		fmt.Printf("Sending is now %s.\n", strings.ToUpper(what))
		return nil
	case "new-chats":
		v := fs.Arg(1)
		if v != "on" && v != "off" {
			return errors.New("use: sending new-chats on, or sending new-chats off")
		}
		if err := st.SetNewChats(ctx, v == "on"); err != nil {
			return err
		}
		st.Event(ctx, "", "new-chats-"+v, "")
		fmt.Printf("New chats and groups are now %s (they also need sending on).\n", strings.ToUpper(v))
		return nil
	case "status":
	default:
		return errors.New("use: sending on|off|status, or sending new-chats on|off")
	}
	on, err := st.SendingEnabled(ctx)
	if err != nil {
		return err
	}
	nc, err := st.NewChatsEnabled(ctx)
	if err != nil {
		return err
	}
	onOff := func(b bool) string {
		if b {
			return "ON"
		}
		return "OFF"
	}
	fmt.Printf("Sending is %s. New chats and groups are %s.\n\nLatest send requests:\n", onOff(on), onOff(nc))
	list, err := st.RecentOutbox(ctx, 15)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("  none")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  ID\tWHEN\tACCOUNT\tKIND\tCHAT\tCHARS\tSTATUS\tDETAIL")
	for _, e := range list {
		kind := e.Op
		if kind == "" {
			kind = "message"
			if e.FileKind != "" {
				kind = e.FileKind
			}
		}
		fmt.Fprintf(w, "  %d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", e.ID, time.Unix(e.RequestedAt, 0).Format("01-02 15:04"),
			e.Account, kind, e.ChatJID, e.TextLen, e.Status, oneLine(e.Detail, 70))
	}
	return w.Flush()
}

// ---- import-export -----------------------------------------------------------

func cmdImportExport(args []string) error {
	fs := flag.NewFlagSet("import-export", flag.ExitOnError)
	var c common
	c.register(fs)
	account := fs.String("account", "", "personal or work")
	chat := fs.String("chat", "", "the chat's id (12345@lid, 120363...@g.us) or its exact name as the log shows it")
	me := fs.String("me", "", "your own name as the export writes it, if it is not one the bridge already knows (comma-separated)")
	order := fs.String("date-order", "", "dmy, mdy or ymd; detected from the file when left out")
	dry := fs.Bool("dry-run", false, "read the file and say what would be added, without adding anything")
	fs.Parse(args)
	if err := validAccount(*account); err != nil {
		return err
	}
	if fs.NArg() != 1 || *chat == "" {
		return errors.New(`use: import-export --account NAME --chat ID_OR_NAME FILE.zip|FILE.txt|-   ("-" reads the file from standard input)`)
	}
	var data []byte
	var err error
	if fs.Arg(0) == "-" {
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 4<<30))
	} else {
		data, err = os.ReadFile(fs.Arg(0))
	}
	if err != nil {
		return err
	}
	txt, files, err := export.Read(data)
	if err != nil {
		return err
	}
	lines, stats, err := export.Parse(txt, *order, time.Local)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	jid := *chat
	if !strings.Contains(jid, "@") {
		list, err := st.ListChats(ctx, logstore.ChatsQuery{Accounts: []string{*account}, NameContains: jid, Limit: 50})
		if err != nil {
			return err
		}
		var exact []logstore.ChatState
		for _, cs := range list {
			if logstore.NormName(cs.Name) == logstore.NormName(jid) {
				exact = append(exact, cs)
			}
		}
		if len(exact) != 1 {
			var names []string
			for _, cs := range list {
				names = append(names, fmt.Sprintf("%s (%s)", cs.Name, cs.ChatJID))
			}
			return fmt.Errorf("%d chats are named exactly %q; pass --chat with the id. Close matches: %s", len(exact), jid, strings.Join(names, "; "))
		}
		jid = exact[0].ChatJID
	}
	var mine []string
	for _, n := range strings.Split(*me, ",") {
		if n = strings.TrimSpace(n); n != "" {
			mine = append(mine, n)
		}
	}
	fmt.Printf("Read %d messages from %s to %s (dates read as %s).\n", len(lines),
		stats.Oldest.Format("2006-01-02"), stats.Newest.Format("2006-01-02"), stats.DateOrder)
	oldest, err := st.OldestRealMessage(ctx, *account, jid)
	if err != nil {
		return err
	}
	if oldest > 0 {
		fmt.Printf("The log already has this chat from %s; only older messages are added.\n", time.Unix(oldest, 0).Format("2006-01-02 15:04"))
	}
	if *dry {
		n := 0
		for _, l := range lines {
			if oldest == 0 || l.At.Unix() < oldest {
				n++
			}
		}
		fmt.Printf("Dry run: %d messages would be added to %s.\n", n, jid)
		return nil
	}
	err = export.Import(ctx, st, lines, files, export.Options{Account: *account, ChatJID: jid, Me: mine,
		MediaDir: c.cfg().MediaDir(), Progress: func(n int) { fmt.Printf("  %d\n", n) }}, &stats)
	if err != nil {
		return err
	}
	st.Event(ctx, *account, "export-imported", fmt.Sprintf("added=%d", stats.Added))
	fmt.Printf("Added %d messages to %s (%d were already there, %d left out because the log already covers that period).\n",
		stats.Added, jid, stats.AlreadyThere, stats.NewerThanLog)
	if stats.AttachmentsKept+stats.AttachmentsGone > 0 {
		fmt.Printf("Attachments: %d kept, %d named but not in the export (export \"with media\" to include them).\n", stats.AttachmentsKept, stats.AttachmentsGone)
	}
	if stats.AttachmentsKept > 0 {
		fmt.Println("The media worker will transcribe and read the kept attachments.")
	}
	return nil
}

// ---- backfill ----------------------------------------------------------------

func cmdBackfill(args []string) error {
	fs := flag.NewFlagSet("backfill", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	what := "status"
	if fs.NArg() > 0 {
		what = fs.Arg(0)
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	switch what {
	case "on", "off":
		if err := st.SetBackfill(ctx, what == "on"); err != nil {
			return err
		}
		st.Event(ctx, "", "backfill-"+what, "")
		fmt.Printf("Older history backfill is now %s.\n", strings.ToUpper(what))
		if what == "on" {
			fmt.Println("The bridge asks your phone for older messages, one chat at a time, about 300 requests an hour per number.")
			fmt.Println("Keep the phone online (Wi-Fi, charging). Check progress with: wa-bridge backfill status")
		}
		return nil
	case "restart":
		if err := st.ResetBackfill(ctx, ""); err != nil {
			return err
		}
		fmt.Println("Every chat will be asked again from its oldest message.")
		return nil
	case "status":
	default:
		return errors.New("use: backfill on, backfill off, backfill status or backfill restart")
	}
	on, err := st.BackfillEnabled(ctx)
	if err != nil {
		return err
	}
	state := "OFF"
	if on {
		state = "ON"
	}
	fmt.Printf("Older history backfill is %s.\n", state)
	accs, err := st.Accounts(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  ACCOUNT\tCHATS\tFINISHED\tIN PROGRESS\tREQUESTS\tOLDEST MESSAGE")
	for _, a := range accs {
		p, err := st.BackfillStatus(ctx, a.Name)
		if err != nil {
			return err
		}
		oldest := "none"
		if p.OldestTS > 0 {
			oldest = time.Unix(p.OldestTS, 0).Format("2006-01-02")
		}
		fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\t%s\n", a.Name, p.Chats, p.Done, p.Started, p.Rounds, oldest)
	}
	return w.Flush()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func cmdSwapAccounts(args []string) error {
	fs := flag.NewFlagSet("swap-accounts", flag.ExitOnError)
	var c common
	c.register(fs)
	yes := fs.Bool("yes", false, "really swap")
	fs.Parse(args)
	if !*yes {
		return errors.New("this relabels every live message between personal and work; stop the bridge, back up /var/lib/wa-bridge/db, then pass --yes")
	}
	// The bridge writes health.json every minute and once more, disconnected,
	// when it stops. Refuse while it looks alive.
	if b, err := os.ReadFile(filepath.Join(c.data, "run", "health.json")); err == nil {
		var h struct {
			Updated  time.Time       `json:"updated"`
			Accounts []bridge.Status `json:"accounts"`
		}
		if json.Unmarshal(b, &h) == nil && time.Since(h.Updated) < 3*time.Minute {
			for _, a := range h.Accounts {
				if a.Connected {
					return errors.New("the bridge is running; stop it first: sudo systemctl stop wa-bridge")
				}
			}
		}
	}
	ctx := context.Background()
	st, err := openStores(ctx, &c)
	if err != nil {
		return err
	}
	defer st.Close()
	s, err := st.SwapAccounts(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Swapped: %d messages and %d chats moved between personal and work; %d imported-only rows removed (re-import next), %d empty chats removed.\n",
		s.MessagesSwapped, s.ChatsSwapped, s.ImportedRowsRemoved, s.ChatsRemoved)
	return nil
}
