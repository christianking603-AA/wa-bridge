package sender

import (
	logstore "wabridge/internal/store"

	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"time"
)

// The send connector and the bridge talk over a Unix socket inside the
// encrypted folder. Only the wabridge user can open it (mode 0600, folder
// 0700). One request, one answer, then the connection closes.

// Requests carry names and ids, never file content: files are read by the
// bridge itself. Answers can list the send-out folder.
const maxRequestBytes = 64 << 10
const maxAnswerBytes = 1 << 20

// A file can take a few minutes to encrypt and upload on a slow line.
const sendTimeout = 5 * time.Minute

// Serve answers send requests on path until ctx ends.
func Serve(ctx context.Context, path string, s *Sender, lg *log.Logger) error {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				_ = os.Remove(path)
				return nil
			}
			if lg != nil {
				lg.Printf("[sender] accept: %v", err)
			}
			time.Sleep(time.Second)
			continue
		}
		go handle(ctx, conn, s)
	}
}

func handle(ctx context.Context, conn net.Conn, s *Sender) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(sendTimeout + 10*time.Second))
	var req Request
	if err := json.NewDecoder(io.LimitReader(conn, maxRequestBytes)).Decode(&req); err != nil {
		_ = json.NewEncoder(conn).Encode(Result{Status: "refused", Detail: "unreadable request"})
		return
	}
	if req.Op == "files" {
		_ = json.NewEncoder(conn).Encode(s.ListFiles())
		return
	}
	// A send must not be cut off half way if the caller hangs up.
	bg := context.WithoutCancel(ctx)
	var res Result
	switch req.Op {
	case "":
		if req.Phone != "" || req.GroupName != "" || len(req.Members) > 0 {
			res = Result{Status: "refused", Detail: "phone, group_name and members belong to new chat and group requests"}
		} else {
			res = s.Send(bg, req)
		}
	case logstore.OpLookup:
		res = s.LookupNumber(bg, req)
	case logstore.OpNewChat:
		res = s.Send(bg, req)
	case logstore.OpNewGroup:
		res = s.NewGroup(bg, req)
	default:
		res = Result{Status: "refused", Detail: "unknown request"}
	}
	_ = json.NewEncoder(conn).Encode(res)
}

// Call sends one request to the bridge and waits for its answer.
func Call(ctx context.Context, path string, req Request) (Result, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return Result{}, errors.New("the bridge is not running or not accepting sends: " + err.Error())
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(sendTimeout))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Result{}, err
	}
	var res Result
	if err := json.NewDecoder(io.LimitReader(conn, maxAnswerBytes)).Decode(&res); err != nil {
		return Result{}, errors.New("no answer from the bridge; the message may or may not have gone out, check the chat on the phone: " + err.Error())
	}
	return res, nil
}
