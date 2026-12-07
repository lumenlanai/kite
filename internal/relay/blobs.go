package relay

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// blob 是一张暂存的附件图片（composer 截图）。大图走引用（dataRef），避免 WS 帧过大
// （[plans/03 ]）：web 先 POST /v1/blobs 拿 dataRef，prompt 只带 dataRef，
// daemon 经出站 HTTPS GET /v1/blobs/:ref 取回喂给 agent。
//
// owner（上传者 account sub）随 blob 记下：getBlob 校
// 「取回方 owner == 上传者 owner」，堵掉「ref 泄露即任意人下他人截图」。dev 逃生（owner=""）不绑。
type blob struct {
	mime  string
	data  []byte
	owner string // 上传者 owner（web actor）；空=dev 逃生上传，不做归属校验
	at    time.Time
}

// BlobStore 是带 TTL 的内存附件暂存。
type BlobStore struct {
	mu   sync.Mutex
	m    map[string]blob
	ttl  time.Duration
	now  func() time.Time
	rand func() string
}

// NewBlobStore 构建附件暂存；ttl 内未取走的 blob 会被清理。
func NewBlobStore(ttl time.Duration) *BlobStore {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &BlobStore{
		m:    make(map[string]blob),
		ttl:  ttl,
		now:  time.Now,
		rand: newBlobRef,
	}
}

// Put 暂存一张图，记下上传者 owner，返回 dataRef。
func (b *BlobStore) Put(mime string, data []byte, owner string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweepLocked()
	ref := b.rand()
	b.m[ref] = blob{mime: mime, data: data, owner: owner, at: b.now()}
	return ref
}

// Get 取回一张图，并带回其上传者 owner（供调用方做归属校验）。
func (b *BlobStore) Get(ref string) (mime string, data []byte, owner string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	bl, found := b.m[ref]
	if !found {
		return "", nil, "", false
	}
	return bl.mime, bl.data, bl.owner, true
}

func (b *BlobStore) sweepLocked() {
	now := b.now()
	for ref, bl := range b.m {
		if now.Sub(bl.at) > b.ttl {
			delete(b.m, ref)
		}
	}
}

func newBlobRef() string {
	var x [12]byte
	if _, err := rand.Read(x[:]); err != nil {
		panic("kite: 无法生成 blob ref: " + err.Error())
	}
	return "blob_" + hex.EncodeToString(x[:])
}
