package manager

import (
	"context"
	"fmt"
	"log"

	"github.com/ma6254/tg_down/internal/database"
	"github.com/ma6254/tg_down/internal/link"
	"github.com/ma6254/tg_down/internal/tgclient/mtproto"
	"github.com/ma6254/tg_down/internal/thumbcache"
	"github.com/ma6254/tg_down/internal/utils"
)

type submission struct {
	m                *Manager
	session          mtproto.Session
	accountID        int64
	overwrite, allow bool
	resp             *CreateResult
	tasks            []*database.DownloadTask
	seen             map[string]bool
}

func newSubmission(m *Manager, session mtproto.Session, accountID int64, overwrite, allow bool, resp *CreateResult) *submission {
	return &submission{m: m, session: session, accountID: accountID, overwrite: overwrite, allow: allow, resp: resp, seen: make(map[string]bool)}
}

func (b *submission) add(chat mtproto.Peer, media *mtproto.Media, fallbackLink string, fallbackMessageID int) {

	if media == nil {
		return
	}
	link := media.Link
	if link == "" {
		link = fallbackLink
	}
	if link == "" {
		b.resp.Skipped = append(b.resp.Skipped, Skip{Link: fallbackLink, Reason: "无法生成媒体下载链接"})
		return
	}
	if !media.Downloadable && !b.allow {
		b.resp.Skipped = append(b.resp.Skipped, Skip{Link: link, Reason: "超过当前账号的单文件上限"})
		return
	}

	if b.seen[link] {
		return
	}
	b.seen[link] = true
	messageID := media.MessageID
	if messageID == 0 {
		messageID = fallbackMessageID
	}
	thumbnailURL := ""
	thumbKey := ""
	if media.Thumb != nil {
		thumbnailURL = b.m.mediaURL(b.session, *media.Thumb)
		thumbKey = thumbcache.Key(*media.Thumb)
	}
	previewURL := ""
	previewKey := ""
	if media.Preview != nil {
		previewURL = b.m.mediaURL(b.session, *media.Preview)
		previewKey = thumbcache.Key(*media.Preview)
	}

	task := &database.DownloadTask{
		Link:      link,
		AccountID: b.accountID,
		ChatID:    chat.ID,
		ChatTitle: chat.Title,
		MessageID: messageID,
		FileName:  media.FileName,
		FileSize:  media.Size,
		Kind:      string(media.Kind),
		MIME:      media.MIME,
		Status:    database.DownloadStatusPending,
		Overwrite: b.overwrite,
		// 记录强制标记：任务执行前会重新解析，需要它来跳过上限校验。
		AllowOverLimit: b.allow,
		ThumbnailURL:   thumbnailURL,
		PreviewURL:     previewURL,
		ThumbKey:       thumbKey,
		PreviewKey:     previewKey,
	}

	b.tasks = append(b.tasks, task)
}

// 同一批按输入顺序写入，包括重下的旧任务。网络解析和事件广播都不占用写事务。
func (b *submission) commit(db *database.DB) error {
	if len(b.tasks) == 0 {
		return nil
	}
	m := b.m
	m.submitMu.Lock()
	defer m.submitMu.Unlock()
	// 先锁住已有任务，再开启写事务，避免与暂停/恢复的落库操作互相等待。
	if b.overwrite {
		links := make([]string, 0, len(b.tasks))
		for _, task := range b.tasks {
			links = append(links, task.Link)
		}
		var ids []uint
		if err := db.Model(&database.DownloadTask{}).Where("link IN ?", links).Pluck("id", &ids).Error; err != nil {
			return err
		}
		var held [transitionSlots]bool
		for _, id := range ids {
			slot := id % uint(len(held))
			if !held[slot] {
				unlock := m.lockTransition(id)
				defer unlock()
				held[slot] = true
			}
		}
	}
	var changed []uint
	var saved CreateResult
	err := db.WithDownloadBatch(func(tx *database.DB) error {
		for _, task := range b.tasks {
			created, err := tx.InsertDownloadTask(task)
			if err != nil {
				return err
			}
			if created {
				saved.Created = append(saved.Created, task.ID)
				changed = append(changed, task.ID)
				continue
			}
			fields := map[string]any{}
			if b.allow && !task.AllowOverLimit {
				fields["allow_over_limit"] = true
			}
			restart := b.overwrite && canRestartTask(task.Status)
			if b.overwrite && (restart || task.Status == database.DownloadStatusPending) {
				fields["overwrite"] = true
				fields["save_path"] = ""
				fields["offset"] = 0
			}
			if restart {
				fields["speed"] = 0
				fields["error"] = ""
				if err := tx.RequeueDownload(task.ID, fields); err != nil {
					return err
				}
				saved.Restarted = append(saved.Restarted, task.ID)
			} else {
				if len(fields) > 0 {
					if err := tx.UpdateDownloadTask(task.ID, fields); err != nil {
						return err
					}
				}
				saved.Existing = append(saved.Existing, task.ID)
			}
			if len(fields) > 0 {
				changed = append(changed, task.ID)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.resp.Created = append(b.resp.Created, saved.Created...)
	b.resp.Restarted = append(b.resp.Restarted, saved.Restarted...)
	b.resp.Existing = append(b.resp.Existing, saved.Existing...)
	if len(changed) > 0 {
		if m.onEvent != nil {
			var rows []database.DownloadTask
			if err := db.Where("id IN ? AND status = ?", changed, database.DownloadStatusPending).Order("queue_order ASC, id ASC").Find(&rows).Error; err != nil {
				log.Printf("读取入队通知失败: %v", err)
			}
			for _, row := range rows {
				m.publishEvent(Event{Type: EventTaskUpdate, Task: m.snapshot(row)})
			}
		}
		m.notifyQueue()
	}
	return nil
}

type commentPost struct {
	target link.Target
	chat   mtproto.Peer
}
type commentBatch struct {
	account          int64
	session          mtproto.Session
	overwrite, allow bool
	posts            []commentPost
}

type commentResolver func(context.Context, mtproto.Session, link.Target) (*mtproto.CommentsResult, error)

func (b *submission) addComments(ctx context.Context, post commentPost, resolve commentResolver) {
	result, err := resolve(ctx, b.session, post.target)
	raw := post.target.Raw
	if err != nil {
		b.resp.Failed = append(b.resp.Failed, Failure{Link: raw, Error: "读取评论区失败: " + err.Error()})
		return
	}
	if result == nil || !result.Available {
		return
	}
	chat := post.chat
	if result.Chat != nil {
		chat = *result.Chat
	}
	media, truncated := collectCommentMedias(result.Comments, maxCommentMedia)
	for _, file := range media {
		b.add(chat, file, "", 0)
	}
	if truncated || result.NextOffsetID != 0 {
		b.resp.Skipped = append(b.resp.Skipped, Skip{Link: raw, Reason: fmt.Sprintf("评论区仅处理前 %d 页、最多 %d 个媒体", maxCommentPages, maxCommentMedia)})
	}
}

// 单独的消费者依次展开评论，不占用文件下载名额，也不依赖提交请求的生命周期。
func (m *Manager) processComments(resolve commentResolver) {
	defer m.wg.Done()
	for {
		select {
		case <-m.ctx.Done():
			return
		case group := <-m.commentQueue:
			var result CreateResult
			b := newSubmission(m, group.session, group.account, group.overwrite, group.allow, &result)
			for _, post := range group.posts {
				if m.ctx.Err() != nil {
					return
				}
				b.addComments(m.ctx, post, resolve)
				if m.ctx.Err() != nil {
					return
				}
				if len(b.tasks) > 0 {
					db, err := utils.OpenDatabase()
					if err == nil {
						err = b.commit(db)
						db.Close()
					}
					if err != nil {
						result.Failed = append(result.Failed, Failure{Link: post.target.Raw, Error: err.Error()})
					}
					b.tasks = nil
				}
			}
			if len(result.Failed) > 0 {
				log.Printf("后台评论区下载失败 %d 项：%s", len(result.Failed), result.Failed[0].Error)
			}
			m.publishEvent(Event{Type: EventCommentsDone, Comments: result})
		}
	}
}
