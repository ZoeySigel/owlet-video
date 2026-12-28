package infracache

import (
	"context"
	"encoding/json"
	domaininteraction "github.com/ZoeySigel/owlet-video/backend/internal/domain/interaction"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type actionStatFakeRedis struct {
	values map[string]string
}

func newActionStatFakeRedis() *actionStatFakeRedis {
	return &actionStatFakeRedis{
		values: map[string]string{},
	}
}

func (r *actionStatFakeRedis) Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	switch typed := value.(type) {
	case string:
		r.values[key] = typed
	case []byte:
		r.values[key] = string(typed)
	default:
		content, _ := json.Marshal(typed)
		r.values[key] = string(content)
	}
	return redis.NewStatusResult("OK", nil)
}

func (r *actionStatFakeRedis) MGet(ctx context.Context, keys ...string) *redis.SliceCmd {
	values := make([]any, 0, len(keys))
	for _, key := range keys {
		if value, ok := r.values[key]; ok {
			values = append(values, value)
			continue
		}
		values = append(values, nil)
	}
	return redis.NewSliceResult(values, nil)
}

func TestSetVideoStatWritesJSONCache(t *testing.T) {
	ctx := context.Background()
	videoID := int64(1005)
	redisClient := newActionStatFakeRedis()

	err := setActionStatJSON(ctx, redisClient, feedStatKey(videoID), videoStatToFeedStat(&domaininteraction.VideoStat{
		VideoID:       videoID,
		LikeCount:     2,
		CommentCount:  3,
		FavoriteCount: 1,
	}))
	if err != nil {
		t.Fatalf("SetVideoStat: %v", err)
	}

	stats, err := getStats(ctx, redisClient, []int64{videoID})
	if err != nil {
		t.Fatalf("getStats: %v", err)
	}
	stat := stats[videoID]
	if stat == nil || stat.LikeCount != 2 || stat.CommentCount != 3 || stat.FavoriteCount != 1 {
		t.Fatalf("unexpected stat: %+v", stat)
	}
}

func TestMissingOrMismatchedStatsRequireDatabaseFallback(t *testing.T) {
	r := newActionStatFakeRedis()
	r.values["video:stat:v1:1"] = `{"VideoID":1,"LikeCount":42}`
	r.values[feedStatKey(2)] = `{"VideoID":99,"LikeCount":42}`
	r.values[feedStatKey(3)] = "broken"
	stats, err := getStats(context.Background(), r, []int64{1, 2, 3})
	if err != nil || len(stats) != 0 {
		t.Fatalf("untrusted counts: %v %v", stats, err)
	}
}
