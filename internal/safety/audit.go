// Package safety holds the read-only audit: version 1 of the bridge must not
// contain any call that sends something to WhatsApp that a contact could see
// or that would change how the owner's phone behaves (messages, read receipts,
// presence, typing, profile or group changes, unlinking).
package safety

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
)

// Forbidden lists whatsmeow client methods that transmit. A call to any of
// them, on any receiver, fails the audit. Method names are matched on the
// selector, so aliasing the client does not hide a call.
var Forbidden = []string{
	// messages
	"SendMessage", "SendFBMessage", "SendPeerMessage", "RevokeMessage", "BuildRevoke", "BuildEdit",
	"BuildReaction", "BuildPollCreation", "BuildPollVote", "SendProtocolMessageReceipt",
	"SendHistorySyncServerErrorReceipt",
	// read receipts and presence (these would stop the owner's phone notifications
	// or show the owner as online / typing)
	"MarkRead", "SendPresence", "SendChatPresence", "SubscribePresence", "SetForceActiveDeliveryReceipts",
	"SetPassive", "SendMediaRetryReceipt",
	// account, profile, privacy, app state
	"Logout", "SetStatusMessage", "SetPrivacySetting", "SetDefaultDisappearingTimer", "SetDisappearingTimer",
	"SendAppState", "MarkNotDirty", "UpdateBlocklist", "SetGroupPhoto", "SetProfilePhoto",
	// groups and newsletters
	"CreateGroup", "LeaveGroup", "JoinGroupWithLink", "JoinGroupWithInvite", "UpdateGroupParticipants",
	"SetGroupName", "SetGroupTopic", "SetGroupLocked", "SetGroupAnnounce", "SetGroupDescription",
	"UpdateGroupRequestParticipants", "LinkGroup", "UnlinkGroup", "SetGroupJoinApprovalMode",
	"SetGroupMemberAddMode", "CreateNewsletter", "FollowNewsletter", "UnfollowNewsletter",
	"NewsletterMarkViewed", "NewsletterSendReaction", "NewsletterToggleMute", "NewsletterSubscribeLiveUpdates",
	// calls, uploads, phone pairing by code, escape hatches
	"RejectCall", "Upload", "UploadReader", "UploadNewsletter", "PairPhone", "DangerousInternals",
	"SendNode", "sendNode",
}

// Allowed is the single exception: the one file that may transmit, and the
// methods it may use there, each exactly once: SendMessage (a message the
// owner approved), Upload (the encrypted upload of an approved file, which
// only works together with that one SendMessage) and CreateGroup (a group
// the owner approved). Every other forbidden method stays forbidden in that
// file too, so it can never mark anything read, show the owner online or
// typing, react, edit, delete, leave or change a group.
//
// internal/bridge/backfill.go may call SendPeerMessage once: a request to
// the owner's own phone for older history, which never reaches a contact.
// TestPeerMessageIsHistoryRequest checks that it only ever carries
// BuildHistorySyncRequest.
var Allowed = map[string][]string{
	"internal/sender/whatsapp.go": {"SendMessage", "Upload", "CreateGroup"},
	"internal/bridge/backfill.go": {"SendPeerMessage"},
}

// Finding is one forbidden call.
type Finding struct {
	Pos    string
	Method string
}

// ScanDir parses every non-test Go file under root (skipping testdata and
// vendor) and returns forbidden calls.
func ScanDir(root string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "vendor", ".git", "build", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := ScanFile(p)
		if err != nil {
			return err
		}
		out = append(out, f...)
		return nil
	})
	return out, err
}

// ScanFile returns forbidden calls in one Go file.
func ScanFile(path string) ([]Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	bad := map[string]bool{}
	for _, m := range Forbidden {
		bad[m] = true
	}
	var out []Finding
	allowed := map[string]bool{}
	slash := filepath.ToSlash(path)
	for f, ms := range Allowed {
		if slash == f || strings.HasSuffix(slash, "/"+f) {
			for _, m := range ms {
				allowed[m] = true
			}
		}
	}
	allowedUses := map[string]int{}
	// The Forbidden and Allowed lists themselves name methods as strings;
	// skip only those declarations.
	type span struct{ from, to token.Pos }
	var lists []span
	for _, decl := range file.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Names) == 1 && file.Name.Name == "safety" &&
					(vs.Names[0].Name == "Forbidden" || vs.Names[0].Name == "Allowed") {
					lists = append(lists, span{vs.Pos(), vs.End()})
				}
			}
		}
	}
	inList := func(n ast.Node) bool {
		for _, l := range lists {
			if n.Pos() >= l.from && n.End() <= l.to {
				return true
			}
		}
		return false
	}
	// reflect and unsafe could reach a method by name without a selector.
	for _, imp := range file.Imports {
		switch strings.Trim(imp.Path.Value, `"`) {
		case "reflect", "unsafe":
			out = append(out, Finding{Pos: fset.Position(imp.Pos()).String(), Method: "import " + imp.Path.Value})
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			// Calls and method values alike (cli.SendMessage(...) and
			// f := cli.SendMessage) are caught.
			if bad[x.Sel.Name] {
				if allowed[x.Sel.Name] {
					allowedUses[x.Sel.Name]++
					if allowedUses[x.Sel.Name] == 1 {
						return true
					}
					out = append(out, Finding{Pos: fset.Position(x.Pos()).String(), Method: x.Sel.Name + " (allowed once in this file, found again)"})
					return true
				}
				out = append(out, Finding{Pos: fset.Position(x.Pos()).String(), Method: x.Sel.Name})
			}
		case *ast.BasicLit:
			// A method name spelled out as a string is a way round the
			// selector check (for example through reflection).
			if x.Kind == token.STRING && !inList(x) && bad[strings.Trim(x.Value, "`\"")] {
				out = append(out, Finding{Pos: fset.Position(x.Pos()).String(), Method: "string " + x.Value})
			}
		}
		return true
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out, nil
}
