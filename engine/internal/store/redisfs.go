package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// formatVersion رقم تنسيق metadata الصفحة. تغيير غير متوافق → الإدخالات القديمة تُعامل كغائبة
// وتُعاد بناؤها تدريجيًا بدل رفض التشغيل (SPEC §13).
const formatVersion = "1"

var (
	errNoIdentity = errors.New("store: identity body is required")
	errBadKey     = errors.New("store: key must be 64 lowercase hex chars")
	keyPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// امتداد ملف كل ترميز على القرص.
var encodingSuffix = map[string]string{Identity: "", Gzip: ".gz", Brotli: ".br"}

// RedisFS التطبيق الافتراضي (SPEC §4.3): metadata والفهارس في Redis، والأجسام ملفات على القرص
// بمسار مشتق من hash المفتاح فقط (SPEC §12: لا مدخلات مستخدم في أسماء الملفات).
//
// مخطط Redis (البادئة barq:):
//
//	page:<key>       HASH  v, status, created, ttl, stale, sie, seq, etag, tags, header, sizes, size, bid
//	tag:<t>:keys     SET   مفاتيح الصفحات الحاملة للوسم
//	tag:<t>:gen      STR   جيل الوسم (ADR-002)
//	seq              STR   التسلسل العام
//	lru              ZSET  مفتاح → آخر وصول (ms)
//	exp              ZSET  مفتاح → Deadline (ms)
//	bytes            STR   مجموع أحجام الأجسام على القرص
//	stats:<unix>     HASH  عدّادات خانة زمنية (lookup) تبدأ عند unix، بـ TTL
//
// السكربتات تبني أسماء مفاتيح الوسوم داخلها، لذا Redis Cluster غير مدعوم في الإصدار الأول.
type RedisFS struct {
	rdb    *redis.Client
	dir    string
	prefix string
	now    func() time.Time
	// bodyGrace مهلة بقاء أجسام النسخة المستبدَلة على القرص: طلب قرأ metadata القديمة قبل
	// الاستبدال يفتح جسمها خلالها (Store.Open). صفر = حذف فوري.
	bodyGrace time.Duration
}

// defaultBodyGrace أطول بكثير من الفجوة بين Get وOpen في طلب واحد، وأقصر من minAge لمسح الأيتام.
const defaultBodyGrace = 10 * time.Second

// NewRedisFS يتصل بـ Redis (كسولًا — المحرك يبدأ حتى لو كان Redis معطلًا ويعمل fail-open)
// وينشئ مجلد الأجسام.
func NewRedisFS(redisURL, dir string) (*RedisFS, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	// Redis معطل يجب أن يُكتشف بسرعة فيتحول الطلب إلى BYPASS (fail-open، SPEC §12)،
	// لا أن ينتظر الزائر جولات إعادة محاولة
	opts.DialTimeout = 500 * time.Millisecond
	opts.DialerRetries = 1
	opts.MaxRetries = 1
	opts.PoolTimeout = time.Second
	opts.ReadTimeout = time.Second
	opts.WriteTimeout = time.Second
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("body dir: %w", err)
	}
	return &RedisFS{rdb: redis.NewClient(opts), dir: dir, prefix: "barq:", now: time.Now, bodyGrace: defaultBodyGrace}, nil
}

func (r *RedisFS) Close() error { return r.rdb.Close() }

func (r *RedisFS) Ping(ctx context.Context) error { return r.rdb.Ping(ctx).Err() }

func (r *RedisFS) k(parts ...string) string  { return r.prefix + strings.Join(parts, "") }
func (r *RedisFS) pageKey(key string) string { return r.k("page:", key) }

// bodyPath: <dir>/<أول حرفين>/<key>.<bid><امتداد الترميز>. كل Put يكتب نسخة باسم جديد بدل الكتابة
// فوق السابقة، فالـ metadata والجسم المقروءان في طلب واحد من نفس النسخة دائمًا.
// bid فارغ = مدخل أقدم من الحقل: <key><امتداد الترميز> كما كان.
func (r *RedisFS) bodyPath(key, bid, encoding string) string {
	name := key
	if bid != "" {
		name += "." + bid
	}
	return filepath.Join(r.dir, key[:2], name+encodingSuffix[encoding])
}

// newBodyID معرّف نسخة أجسام: 16 hex عشوائي (لا مدخلات مستخدم في أسماء الملفات، SPEC §12).
func newBodyID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("body id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

var bodyIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// removeBodies يحذف ملفات نسخة أجسام بكل ترميزاتها.
func (r *RedisFS) removeBodies(key, bid string) {
	for enc := range encodingSuffix {
		_ = os.Remove(r.bodyPath(key, bid, enc))
	}
}

// retireBodies يحذف نسخة مستبدَلة بعد bodyGrace. ضياع المؤقت بإعادة التشغيل يتركها لمسح الأيتام.
func (r *RedisFS) retireBodies(key, bid string) {
	if r.bodyGrace <= 0 {
		r.removeBodies(key, bid)
		return
	}
	time.AfterFunc(r.bodyGrace, func() { r.removeBodies(key, bid) })
}

func ms(t time.Time) int64 { return t.UnixMilli() }

// ── الأجيال ─────────────────────────────────────────────────────────────

func (r *RedisFS) Seq(ctx context.Context) (uint64, error) {
	v, err := r.rdb.Get(ctx, r.k("seq")).Uint64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return v, err
}

var bumpScript = redis.NewScript(`
local seq = redis.call('INCR', KEYS[1])
for i = 1, #ARGV - 1 do
  redis.call('SET', ARGV[1] .. ARGV[i + 1] .. ':gen', seq)
end
return seq`)

func (r *RedisFS) BumpTags(ctx context.Context, tags []string) (uint64, error) {
	args := make([]any, 0, len(tags)+1)
	args = append(args, r.k("tag:"))
	for _, t := range tags {
		args = append(args, t)
	}
	var seq uint64
	// الإبطال لا يفشل لأن المخزن ممتلئ: محتوى محذوف يبقى أمام الزوار أسوأ من صفحات قديمة تُخرج من الكاش
	err := r.withRoom(ctx, purgeRoomTries, func() (err error) {
		seq, err = bumpScript.Run(ctx, r.rdb, []string{r.k("seq")}, args...).Uint64()
		return err
	})
	return seq, err
}

func (r *RedisFS) TagGens(ctx context.Context, tags []string) ([]uint64, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	keys := make([]string, len(tags))
	for i, t := range tags {
		keys[i] = r.k("tag:", t, ":gen")
	}
	vals, err := r.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]uint64, len(vals))
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[i], _ = strconv.ParseUint(s, 10, 64)
		}
	}
	return out, nil
}

// ── الصفحات ─────────────────────────────────────────────────────────────

func (r *RedisFS) Get(ctx context.Context, key string) (*Entry, error) {
	pipe := r.rdb.Pipeline()
	h := pipe.HGetAll(ctx, r.pageKey(key))
	// LRU تقريبي: وقت آخر وصول مع كل قراءة، فقط إن كانت الصفحة موجودة (XX)
	pipe.ZAddXX(ctx, r.k("lru"), redis.Z{Score: float64(ms(r.now())), Member: key})
	_, _ = pipe.Exec(ctx)
	// خطأ القراءة وحده يُفشل القراءة. تحديث وقت الوصول كتابة، وRedis الممتلئ (noeviction) يرفضها: لو أُعيد خطؤها
	// لتوقف الكاش كله لحظة امتلاء المخزن (ADR-011).
	if err := h.Err(); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	m := h.Val()
	if len(m) == 0 || m["v"] != formatVersion {
		return nil, ErrNotFound
	}
	return decodeEntry(key, m)
}

func decodeEntry(key string, m map[string]string) (*Entry, error) {
	e := &Entry{Key: key, ETag: m["etag"], BodyID: m["bid"]}
	var err error
	num := func(field string) int64 {
		if err != nil {
			return 0
		}
		var n int64
		n, err = strconv.ParseInt(m[field], 10, 64)
		return n
	}
	e.Status = int(num("status"))
	e.CreatedAt = time.UnixMilli(num("created"))
	e.TTL = time.Duration(num("ttl")) * time.Millisecond
	e.Stale = time.Duration(num("stale")) * time.Millisecond
	e.StaleIfError = time.Duration(num("sie")) * time.Millisecond
	e.Seq = uint64(num("seq"))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", key, err)
	}
	if err := json.Unmarshal([]byte(m["tags"]), &e.Tags); err != nil {
		return nil, fmt.Errorf("decode %s tags: %w", key, err)
	}
	if err := json.Unmarshal([]byte(m["header"]), &e.Header); err != nil {
		return nil, fmt.Errorf("decode %s header: %w", key, err)
	}
	if err := json.Unmarshal([]byte(m["sizes"]), &e.Sizes); err != nil {
		return nil, fmt.Errorf("decode %s sizes: %w", key, err)
	}
	// حقول أُضيفت في المرحلة 5 — غيابها (مدخل أقدم) يعني فقط أن الصفحة لا تُجدَّد خلفيًا
	e.Host, e.URI = m["host"], m["uri"]
	if v := m["rqh"]; v != "" {
		if err := json.Unmarshal([]byte(v), &e.ReqHeader); err != nil {
			return nil, fmt.Errorf("decode %s req header: %w", key, err)
		}
	}
	// المرحلة 7: غيابه = صفحة بلا أجزاء
	if v := m["inc"]; v != "" {
		if err := json.Unmarshal([]byte(v), &e.Includes); err != nil {
			return nil, fmt.Errorf("decode %s includes: %w", key, err)
		}
	}
	return e, nil
}

func (r *RedisFS) Open(_ context.Context, e *Entry, encoding string) (io.ReadCloser, error) {
	if !keyPattern.MatchString(e.Key) || (e.BodyID != "" && !bodyIDPattern.MatchString(e.BodyID)) {
		return nil, errBadKey
	}
	if _, ok := encodingSuffix[encoding]; !ok {
		return nil, ErrNotFound
	}
	f, err := os.Open(r.bodyPath(e.Key, e.BodyID, encoding))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

// putScript يستبدل metadata الصفحة ذريًا ويحدّث فهارس الوسوم والحجم.
// KEYS: page, lru, exp, bytes — ARGV: key, size, deadline, now, tagPrefix, tagsJSON, ثم أزواج الحقول.
// يعيد {كانت موجودة (0/1), bid السابق} كي يُحذف جسم النسخة المستبدَلة.
var putScript = redis.NewScript(`
local page, key, size, prefix = KEYS[1], ARGV[1], tonumber(ARGV[2]), ARGV[5]
-- أول كتابة أمر يرفضه Redis الممتلئ، فيفشل السكربت قبل أي تغيير. DEL أولًا كان يفتح بقية الأوامر فوق الحد بلا نهاية.
redis.call('INCRBY', KEYS[4], 0)
local newTags = cjson.decode(ARGV[6])
local keep = {}
for _, t in ipairs(newTags) do keep[t] = true end
local old = redis.call('HMGET', page, 'tags', 'size', 'bid')
if old[1] then
  for _, t in ipairs(cjson.decode(old[1])) do
    if not keep[t] then redis.call('SREM', prefix .. t .. ':keys', key) end
  end
end
redis.call('DEL', page)
redis.call('HSET', page, unpack(ARGV, 7))
for _, t in ipairs(newTags) do redis.call('SADD', prefix .. t .. ':keys', key) end
redis.call('INCRBY', KEYS[4], size - (tonumber(old[2]) or 0))
redis.call('ZADD', KEYS[2], ARGV[4], key)
redis.call('ZADD', KEYS[3], ARGV[3], key)
if not old[1] then return {0, ''} end
return {1, old[3] or ''}`)

func (r *RedisFS) Put(ctx context.Context, e *Entry) error {
	if !keyPattern.MatchString(e.Key) {
		return errBadKey
	}
	if _, ok := e.Bodies[Identity]; !ok {
		return errNoIdentity
	}

	for enc := range e.Bodies {
		if _, ok := encodingSuffix[enc]; !ok {
			return fmt.Errorf("store: unknown encoding %q", enc)
		}
	}
	bid, err := newBodyID()
	if err != nil {
		return err
	}
	sizes := make(map[string]int64, len(e.Bodies))
	var total int64
	for enc, b := range e.Bodies {
		if err := r.writeBody(r.bodyPath(e.Key, bid, enc), b); err != nil {
			r.removeBodies(e.Key, bid)
			return err
		}
		sizes[enc] = int64(len(b))
		total += int64(len(b))
	}

	tagsJSON, _ := json.Marshal(nonNil(e.Tags))
	headerJSON, _ := json.Marshal(e.Header)
	sizesJSON, _ := json.Marshal(sizes)
	reqHeaderJSON, _ := json.Marshal(e.ReqHeader)
	now := r.now()
	args := []any{
		e.Key, total, ms(e.Deadline()), ms(now), r.k("tag:"), string(tagsJSON),
		"v", formatVersion,
		"status", e.Status,
		"created", ms(e.CreatedAt),
		"ttl", e.TTL.Milliseconds(),
		"stale", e.Stale.Milliseconds(),
		"sie", e.StaleIfError.Milliseconds(),
		"seq", e.Seq,
		"etag", e.ETag,
		"tags", string(tagsJSON),
		"header", string(headerJSON),
		"sizes", string(sizesJSON),
		"size", total,
		"host", e.Host,
		"uri", e.URI,
		"rqh", string(reqHeaderJSON),
		"bid", bid,
	}
	if len(e.Includes) > 0 {
		incJSON, _ := json.Marshal(e.Includes)
		args = append(args, "inc", string(incJSON))
	}
	keys := []string{r.pageKey(e.Key), r.k("lru"), r.k("exp"), r.k("bytes")}
	var res []any
	err = r.withRoom(ctx, putRoomTries, func() (err error) {
		res, err = putScript.Run(ctx, r.rdb, keys, args...).Slice()
		return err
	})
	if err != nil {
		r.removeBodies(e.Key, bid)
		return fmt.Errorf("put metadata: %w", err)
	}
	// النسخة المستبدَلة (بكل ترميزاتها) تُحذف بعد مهلة: قد يكون طلبٌ قرأ metadata ها ولم يفتح جسمها بعد
	if len(res) == 2 && res[0] == int64(1) {
		if old, _ := res[1].(string); old != bid {
			r.retireBodies(e.Key, old)
		}
	}
	return nil
}

// writeBody يكتب إلى ملف مؤقت في نفس المجلد ثم rename: لا ملف نصف مكتوب يُقرأ أبدًا (SPEC §11).
func (r *RedisFS) writeBody(dst string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return fmt.Errorf("body dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-")
	if err != nil {
		return fmt.Errorf("body temp: %w", err)
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp.Name(), 0o640)); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("body write: %w", err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("body rename: %w", err)
	}
	return nil
}

// deleteScript يعيد {الحجم المحرَّر, bid}، وصفرًا ونصًا فارغًا إن لم تكن الصفحة موجودة.
var deleteScript = redis.NewScript(`
local page, key, prefix = KEYS[1], ARGV[1], ARGV[2]
local old = redis.call('HMGET', page, 'tags', 'size', 'bid')
redis.call('ZREM', KEYS[2], key)
redis.call('ZREM', KEYS[3], key)
if not old[1] then return {0, ''} end
for _, t in ipairs(cjson.decode(old[1])) do redis.call('SREM', prefix .. t .. ':keys', key) end
redis.call('DEL', page)
local size = tonumber(old[2]) or 0
redis.call('DECRBY', KEYS[4], size)
return {size, old[3] or ''}`)

func (r *RedisFS) Delete(ctx context.Context, key string) error {
	_, err := r.del(ctx, key)
	return err
}

func (r *RedisFS) del(ctx context.Context, key string) (int64, error) {
	if !keyPattern.MatchString(key) {
		return 0, errBadKey
	}
	keys := []string{r.pageKey(key), r.k("lru"), r.k("exp"), r.k("bytes")}
	res, err := deleteScript.Run(ctx, r.rdb, keys, key, r.k("tag:")).Slice()
	if err != nil {
		return 0, fmt.Errorf("delete metadata: %w", err)
	}
	size, _ := res[0].(int64)
	bid, _ := res[1].(string)
	// حذف فوري: قارئ متأخر يجد ErrNotFound والصفحة غائبة أصلًا. النسخ الأقدم المنتظرة مهلتها
	// تُحذف بمؤقتها، أو بمسح الأيتام
	r.removeBodies(key, bid)
	return size, nil
}

func (r *RedisFS) Keys(ctx context.Context, tag string) ([]string, error) {
	keys, err := r.rdb.SMembers(ctx, r.k("tag:", tag, ":keys")).Result()
	if err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return keys, nil
}

// Bytes الحجم الكلي المسجّل للأجسام.
func (r *RedisFS) Bytes(ctx context.Context) (int64, error) {
	n, err := r.rdb.Get(ctx, r.k("bytes")).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return n, err
}

func (r *RedisFS) TagSizes(ctx context.Context, tags []string) ([]int64, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	pipe := r.rdb.Pipeline()
	cmds := make([]*redis.IntCmd, len(tags))
	for i, t := range tags {
		cmds[i] = pipe.SCard(ctx, r.k("tag:", t, ":keys"))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	out := make([]int64, len(tags))
	for i, c := range cmds {
		out[i] = c.Val()
	}
	return out, nil
}

func (r *RedisFS) Usage(ctx context.Context) (Usage, error) {
	pipe := r.rdb.Pipeline()
	pages := pipe.ZCard(ctx, r.k("exp"))
	bytes := pipe.Get(ctx, r.k("bytes"))
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return Usage{}, err
	}
	n, err := bytes.Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return Usage{}, err
	}
	return Usage{Pages: pages.Val(), Bytes: n}, nil
}

// Scan عبر ZSCAN على فهرس exp: كل صفحة مخزنة فيه مرة واحدة.
func (r *RedisFS) Scan(ctx context.Context, cursor uint64, count int) ([]string, uint64, error) {
	pairs, next, err := r.rdb.ZScan(ctx, r.k("exp"), cursor, "", int64(max(count, 1))).Result()
	if err != nil {
		return nil, 0, err
	}
	keys := make([]string, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 { // عضو ثم درجة
		keys = append(keys, pairs[i])
	}
	return keys, next, nil
}

func (r *RedisFS) statsKey(bucket time.Time) string {
	return r.k("stats:", strconv.FormatInt(bucket.Unix(), 10))
}

func (r *RedisFS) AddStats(ctx context.Context, bucket time.Time, counts map[string]int64, ttl time.Duration) error {
	key := r.statsKey(bucket)
	pipe := r.rdb.TxPipeline()
	for k, v := range counts {
		if v != 0 {
			pipe.HIncrBy(ctx, key, k, v)
		}
	}
	pipe.Expire(ctx, key, ttl)
	_, err := pipe.Exec(ctx)
	return err
}

func (r *RedisFS) StatsRange(ctx context.Context, from, to time.Time, step time.Duration) ([]StatsBucket, error) {
	times := bucketTimes(from, to, step)
	if len(times) == 0 {
		return nil, nil
	}
	pipe := r.rdb.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(times))
	for i, t := range times {
		cmds[i] = pipe.HGetAll(ctx, r.statsKey(t))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	out := make([]StatsBucket, len(times))
	for i, t := range times {
		counts := make(map[string]int64)
		for k, v := range cmds[i].Val() {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				counts[k] = n
			}
		}
		out[i] = StatsBucket{Start: t, Counts: counts}
	}
	return out, nil
}

const sweepBatch = 500

func (r *RedisFS) Sweep(ctx context.Context, now time.Time, maxBytes int64) (SweepResult, error) {
	var res SweepResult
	// 1) المنتهية: فهرس exp مرتب بالـ Deadline
	for {
		keys, err := r.rdb.ZRangeByScore(ctx, r.k("exp"), &redis.ZRangeBy{
			Min: "-inf", Max: strconv.FormatInt(ms(now), 10), Count: sweepBatch,
		}).Result()
		if err != nil {
			return res, err
		}
		for _, k := range keys {
			if err := r.Delete(ctx, k); err != nil {
				return res, err
			}
			res.Expired++
		}
		if len(keys) < sweepBatch {
			break
		}
	}
	// 2) الحجم: إخراج الأقدم وصولًا حتى 90% من الحد
	total, err := r.Bytes(ctx)
	if err != nil {
		return res, err
	}
	if maxBytes > 0 && total > maxBytes {
		// صفحة صفحة من الأقدم وصولًا حتى الهدف — لا دفعة كاملة قد تُخرج صفحات مستخدمة
		target := maxBytes * 9 / 10
	evict:
		for total > target {
			keys, err := r.rdb.ZRange(ctx, r.k("lru"), 0, 99).Result()
			if err != nil {
				return res, err
			}
			if len(keys) == 0 {
				break
			}
			for _, k := range keys {
				freed, err := r.del(ctx, k)
				if err != nil {
					return res, err
				}
				total -= freed
				res.Evicted++
				if total <= target {
					break evict
				}
			}
		}
	}
	res.Bytes = total
	return res, nil
}

// SweepOrphans يحذف ملفات أجسام لا تشير إليها metadata (انقطاع بين كتابة الملف وتسجيله، أو نسخة
// مستبدَلة ضاع مؤقت حذفها بإعادة التشغيل) وملفات مؤقتة متروكة، الأقدم من minAge فقط كي لا يلمس
// كتابة جارية. يعيد عدد الملفات المحذوفة.
func (r *RedisFS) SweepOrphans(ctx context.Context, minAge time.Duration) (int, error) {
	cutoff := r.now().Add(-minAge)
	removed := 0
	type candidate struct{ path, key, bid string }
	var batch []candidate

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		pipe := r.rdb.Pipeline()
		cmds := make([]*redis.SliceCmd, len(batch))
		for i, c := range batch {
			cmds[i] = pipe.HMGet(ctx, r.pageKey(c.key), "v", "bid")
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for i, c := range batch {
			v := cmds[i].Val()
			current, _ := v[1].(string)
			if (v[0] == nil || current != c.bid) && os.Remove(c.path) == nil {
				removed++
			}
		}
		batch = batch[:0]
		return nil
	}

	err := filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil // اختفى أثناء المسح، أو حديث جدًا
		}
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") {
			if os.Remove(path) == nil {
				removed++
			}
			return nil
		}
		key, bid, versioned := strings.Cut(strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), ".br"), ".")
		if !keyPattern.MatchString(key) || (versioned && !bodyIDPattern.MatchString(bid)) {
			return nil // ملف ليس لنا — لا نلمسه
		}
		batch = append(batch, candidate{path, key, bid})
		if len(batch) == sweepBatch {
			return flush()
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	return removed, flush()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
