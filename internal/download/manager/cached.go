package manager

import (
	"context"

	"github.com/ma6254/tg_down/internal/config"
	"github.com/ma6254/tg_down/internal/database"
	"github.com/ma6254/tg_down/internal/link"
	"github.com/ma6254/tg_down/internal/msgcache"
	"github.com/ma6254/tg_down/internal/tgclient/mtproto"
)

type linkResolver func(context.Context, []link.Target) ([]mtproto.LinkResult, error)

// 复用服务端预览的元数据，不接受客户端提供的文件名、大小或下载权限。
// 执行下载时仍重新定位消息以取得有效的 FileReference。
func resolveForQueue(ctx context.Context, db *database.DB, account int64, targets []link.Target, source string, resolve linkResolver) ([]mtproto.LinkResult, error) {
	enabled, err := config.NewStore(db).Bool(config.KeyMessageCacheEnabled)
	if err != nil || !enabled {
		return resolve(ctx, targets)
	}
	cache := msgcache.New(db)
	lookups := targets
	// 单行按钮可能选中相册里另一条消息。用原帖查缓存，再严格匹配所选媒体的链接。
	if source != "" && len(targets) == 1 {
		if parent, e := link.Parse(source); e == nil && parent.Key() != targets[0].Key() {
			lookups = append(append([]link.Target{}, targets...), parent)
		}
	}
	peers, maxSize, err := cache.LoadPeers(account, lookups)
	if err != nil {
		return resolve(ctx, targets)
	}
	groups := map[int64][]int{}
	ids := make([]int, len(lookups))
	for i, peer := range peers {
		id := lookups[i].MessageID
		if lookups[i].IsComment() {
			id = lookups[i].CommentID
		}
		ids[i] = id
		groups[peer.ID] = append(groups[peer.ID], id)
	}
	entries := make(map[int64]map[int]msgcache.Entry)
	for id, list := range groups {
		if rows, e := cache.Lookup(id, account, list); e == nil {
			entries[id] = rows
		}
	}
	results := make([]mtproto.LinkResult, len(targets))
	hit := make([]bool, len(targets))
	for i, t := range lookups {
		peer, ok := peers[i]
		if !ok {
			continue
		}
		entry := entries[peer.ID][ids[i]]
		if !entry.Fresh || entry.AccountID != account || entry.Status != database.MessageStatusOK {
			continue
		}
		r := entry.Result
		if r.Chat.ID != peer.ID || r.Chat.Kind != peer.Kind {
			continue
		}
		pos := i
		if i >= len(targets) {
			if hit[0] {
				continue
			}
			pos = 0
			var match *mtproto.Media
			for _, media := range selectMedias(&r, false) {
				if media == nil {
					continue
				}
				if candidate, e := link.Parse(media.Link); e == nil && candidate.Key() == targets[0].Key() {
					match = media
					break
				}
			}
			if match == nil {
				continue
			}
			r.Media = match
			r.MessageID = match.MessageID
			r.Medias = nil
			t = targets[0]
		}
		if maxSize > 0 {
			for _, media := range append([]*mtproto.Media{r.Media}, r.Medias...) {
				if media != nil {
					media.MaxSize = maxSize
					media.Downloadable = media.Size <= maxSize
				}
			}
		}
		r.Target = t
		r.Cached = true
		results[pos] = r
		hit[pos] = true
	}
	var missing []link.Target
	var positions []int
	for i, t := range targets {
		if !hit[i] {
			missing = append(missing, t)
			positions = append(positions, i)
		}
	}
	if len(missing) == 0 {
		return results, nil
	}
	fresh, err := resolve(ctx, missing)
	if err != nil {
		return nil, err
	}
	for i, r := range fresh {
		results[positions[i]] = r
	}
	return results, nil
}
