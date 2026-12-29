package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ma6254/tg_down/internal/account"
	"github.com/ma6254/tg_down/internal/config"
	"github.com/ma6254/tg_down/internal/database"
	"github.com/ma6254/tg_down/internal/link"
	"github.com/ma6254/tg_down/internal/msgcache"
	"github.com/ma6254/tg_down/internal/tgclient/mtproto"
	"github.com/ma6254/tg_down/internal/utils"
)

func prepareSubmission(t *testing.T) (*database.DB, int64, mtproto.Peer, []string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TG_DOWN_HOME", root)
	db, err := utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	path := filepath.Join(root, "test.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := account.New(db)
	acc, err := svc.Record(account.RecordInput{Kind: database.AccountKindMTProto, SessionPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetCurrentAccountID(acc.ID); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{config.KeyMessageCacheEnabled, config.KeyDownloadComments, config.KeyDownloadOverwrite} {
		if err := config.NewStore(db).Set(key, "true"); err != nil {
			t.Fatal(err)
		}
	}
	peer := mtproto.Peer{Kind: mtproto.PeerKindChannel, ID: 42, Username: "sample", Title: "Test"}
	c := msgcache.New(db)
	if err := c.SavePeers(acc.ID, mtproto.MaxFileSize, []msgcache.PeerEntry{{Key: "u:sample", Peer: peer}}); err != nil {
		t.Fatal(err)
	}
	var links []string
	var results []mtproto.LinkResult
	for i := 1; i <= 200; i++ {
		raw := peer.MessageURL(i)
		target, err := link.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		media := &mtproto.Media{MessageID: i, Link: raw, FileName: "file", Size: 123, Downloadable: true}
		result := mtproto.LinkResult{MessageID: i, Chat: peer, Target: target, Media: media}
		if i == 1 {
			result.Medias = []*mtproto.Media{media, {MessageID: 201, Link: peer.MessageURL(201), Size: 100, Downloadable: true}}
			result.CommentSection = &mtproto.CommentSection{Available: true}
		}
		results = append(results, result)
		links = append(links, raw)
	}
	if err := c.Save(peer.ID, acc.ID, results); err != nil {
		t.Fatal(err)
	}
	return db, acc.ID, peer, links
}

// 无有效登录且不启动下载 worker；完整的 Create 必须仅依赖预览缓存。
func TestCachedSubmission(t *testing.T) {
	db, _, peer, links := prepareSubmission(t)
	m := New(Config{OnEvent: func(Event) {}})
	defer m.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	submit := func(req CreateRequest) CreateResult {
		t.Helper()
		start := time.Now()
		result, err := m.Create(ctx, req)
		t.Logf("links=%d created=%d restarted=%d took=%v", len(req.Links), len(result.Created), len(result.Restarted), time.Since(start))
		if err != nil || len(result.Failed) > 0 {
			t.Fatalf("%v %v", err, result.Failed)
		}
		return result
	}
	a := submit(CreateRequest{Links: []string{peer.MessageURL(201)}, Single: true, PreviewLink: links[0]})
	if len(a.Created) != 1 || a.PendingComments != 0 {
		t.Fatal(a)
	}
	row, err := db.GetDownloadTask(a.Created[0])
	if err != nil || row.MessageID != 201 {
		t.Fatalf("wrong album member: %+v", row)
	}
	b := submit(CreateRequest{Links: links[:4], BackgroundComments: true})
	if len(b.Created) != 4 || len(b.Existing) != 1 || b.PendingComments != 1 || len(m.commentQueue) != 1 {
		t.Fatal(b)
	}
	if err := db.Exec("UPDATE download_tasks SET status='done'").Error; err != nil {
		t.Fatal(err)
	}
	c := submit(CreateRequest{Links: links, Single: true})
	if len(c.Created) != 196 || len(c.Restarted) != 4 {
		t.Fatal(c)
	}
	tasks, err := db.ListQueue(1)
	if err != nil || len(tasks) != 201 {
		t.Fatal(err, len(tasks))
	}
	for i, task := range tasks[:200] {
		if task.MessageID != i+1 {
			t.Fatalf("position %d: %d", i, task.MessageID)
		}
	}
}

func TestMixedSubmission(t *testing.T) {
	db, accountID, _, links := prepareSubmission(t)
	var targets []link.Target
	for _, raw := range []string{links[1], "https://t.me/sample/999", links[2]} {
		target, _ := link.Parse(raw)
		targets = append(targets, target)
	}
	var requested []link.Target
	resolve := func(_ context.Context, missing []link.Target) ([]mtproto.LinkResult, error) {
		requested = missing
		out := make([]mtproto.LinkResult, len(missing))
		for i, v := range missing {
			out[i].Target = v
		}
		return out, nil
	}
	read := func(account int64) []mtproto.LinkResult {
		rows, err := resolveForQueue(context.Background(), db, account, targets, "", resolve)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	r := read(accountID)
	if len(requested) != 1 || requested[0].MessageID != 999 || !r[0].Cached || !r[2].Cached || r[1].Target.MessageID != 999 {
		t.Fatal("cache hit order")
	}
	read(accountID + 1)
	if len(requested) != 3 {
		t.Fatal("cross-account hit")
	}
	if err := config.NewStore(db).Set(config.KeyMessageCacheEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	read(accountID)
	if len(requested) != 3 {
		t.Fatal("cache bypass")
	}
}

func TestCommentsAfterResponse(t *testing.T) {
	db, _, peer, links := prepareSubmission(t)
	completed := make(chan CreateResult, 1)
	m := New(Config{OnEvent: func(e Event) {
		if e.Type == EventCommentsDone {
			completed <- e.Comments
		}
	}})
	defer m.Stop(context.Background())
	allow := make(chan struct{})
	m.wg.Add(1)
	go m.processComments(func(ctx context.Context, _ mtproto.Session, target link.Target) (*mtproto.CommentsResult, error) {
		select {
		case <-allow:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &mtproto.CommentsResult{Available: true, Chat: &peer, Comments: []mtproto.Comment{{Media: &mtproto.Media{MessageID: 300, Link: peer.MessageURL(300), Downloadable: true}}}}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	resp, err := m.Create(ctx, CreateRequest{Links: links[:1], BackgroundComments: true})
	cancel()
	if err != nil || len(resp.Created) != 2 || resp.PendingComments != 1 {
		t.Fatal(resp, err)
	}
	close(allow)
	select {
	case result := <-completed:
		if len(result.Created) != 1 || len(result.Failed) != 0 {
			t.Fatal(result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing comments.done")
	}
	rows, err := db.ListQueue(5)
	if err != nil || len(rows) != 3 || rows[0].MessageID != 1 || rows[1].MessageID != 201 || rows[2].MessageID != 300 {
		t.Fatal(err, rows)
	}
}
