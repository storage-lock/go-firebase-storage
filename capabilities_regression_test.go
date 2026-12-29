package firebase_storage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/storage-lock/go-storage"
	storage_lock "github.com/storage-lock/go-storage-lock"
)

// TestCapabilitiesHonest 守着"能力声明不得虚标"这条底线。
// 这个后端的 UpdateWithVersion / DeleteWithVersion 都是"先 GET 再写/删"，
// 中间存在竞态窗口，且 GetTime 只是本机时间，因此它不能声明任何锁能力。
// 历史缺陷：曾声明 CapabilityAtomicDelete，让 SupportsAtomicDelete 返回 true，
// 上层据此认为释放走的是真正的条件删除，实际不是。
func TestCapabilitiesHonest(t *testing.T) {
	s := &FirebaseStorage{}
	caps := s.Capabilities()
	if len(caps) != 0 {
		t.Fatalf("firebase 不支持任何锁能力，实际声明了 %v", caps)
	}
	for _, c := range []storage.StorageCapability{
		storage.CapabilityCAS,
		storage.CapabilityReliableTime,
		storage.CapabilityAtomicDelete,
		storage.CapabilityWatch,
		storage.CapabilityAtomicBatch,
	} {
		if storage.HasCapability(s, c) {
			t.Fatalf("不应声明 %s", c)
		}
	}
	missing := storage.CheckCapabilities(s)
	if len(missing) != len(storage.MustCapabilities) {
		t.Fatalf("应缺少全部必要能力，实际 missing=%v", missing)
	}
	if storage.SupportsAtomicDelete(s) {
		t.Fatal("SupportsAtomicDelete 不应为 true：释放路径没有真正原子的条件删除")
	}
	_, err := storage_lock.NewStorageLockWithOptions(s, storage_lock.NewStorageLockOptionsWithLockId("k"))
	if err == nil {
		t.Fatal("NewStorageLock 应拒绝在 firebase 上创建锁")
	}
	if !errors.Is(err, storage_lock.ErrStorageCapabilityMissing) {
		t.Fatalf("应以 ErrStorageCapabilityMissing 拒绝，got %v", err)
	}
}

// fakeFirebase 是一个最小的 Firebase REST 替身：GET/PUT/DELETE 都按
// "路径 → JSON 值"存取，不存在的 key 返回 200 + null（与真实 REST 行为一致）。
type fakeFirebase struct {
	mu     sync.Mutex
	values map[string]json.RawMessage
}

func (f *fakeFirebase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		v, ok := f.values[r.URL.Path]
		if !ok {
			_, _ = w.Write([]byte("null"))
			return
		}
		_, _ = w.Write(v)
	case http.MethodPut:
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.values[r.URL.Path] = raw
		_, _ = w.Write(raw)
	case http.MethodDelete:
		if _, ok := f.values[r.URL.Path]; !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("null"))
			return
		}
		delete(f.values, r.URL.Path)
		_, _ = w.Write([]byte("null"))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newFakeStorage(t *testing.T) *FirebaseStorage {
	t.Helper()
	srv := httptest.NewServer(&fakeFirebase{values: map[string]json.RawMessage{}})
	t.Cleanup(srv.Close)
	s, err := NewFirebaseStorage(context.Background(), &FirebaseStorageOptions{
		DatabaseURL: srv.URL + "/",
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("初始化失败: %v", err)
	}
	return s
}

// TestGetMissingReturnsErrLockNotFound 守着 Get 的契约：
// Firebase REST 对不存在的 key 返回 200 + null，必须翻译成 ErrLockNotFound。
// 否则上层拿到 "null" 会把它当成一条存在的记录去反序列化。
func TestGetMissingReturnsErrLockNotFound(t *testing.T) {
	s := newFakeStorage(t)
	_, err := s.Get(context.Background(), "absent")
	if !errors.Is(err, ErrLockNotFound) {
		t.Fatalf("不存在的记录应返回 ErrLockNotFound，got %v", err)
	}
}

// TestGetExistingRecordRoundTrip 确认上一条修复没有把正常记录也当成不存在。
func TestGetExistingRecordRoundTrip(t *testing.T) {
	s := newFakeStorage(t)
	info := &storage.LockInformation{LockId: "present", OwnerId: "o1", Version: 3}
	if err := s.CreateWithVersion(context.Background(), "present", 3, info); err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	raw, err := s.Get(context.Background(), "present")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	var back storage.LockInformation
	if err := json.Unmarshal([]byte(raw), &back); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if back.OwnerId != "o1" || back.Version != 3 {
		t.Fatalf("往返数据不一致: %+v", back)
	}
}

// TestDeleteWithVersionMissingReturnsVersionMiss 守着条件写的错误映射：
// 记录不存在时必须返回 ErrVersionMiss，而不是把 ErrLockNotFound 抛给上层。
func TestDeleteWithVersionMissingReturnsVersionMiss(t *testing.T) {
	s := newFakeStorage(t)
	err := s.DeleteWithVersion(context.Background(), "absent", 1, &storage.LockInformation{LockId: "absent"})
	if !errors.Is(err, storage.ErrVersionMiss) {
		t.Fatalf("记录不存在时应返回 ErrVersionMiss，got %v", err)
	}
}

// TestUpdateWithVersionMissingReturnsVersionMiss 同上，更新路径。
func TestUpdateWithVersionMissingReturnsVersionMiss(t *testing.T) {
	s := newFakeStorage(t)
	err := s.UpdateWithVersion(context.Background(), "absent", 1, 2, &storage.LockInformation{LockId: "absent"})
	if !errors.Is(err, storage.ErrVersionMiss) {
		t.Fatalf("记录不存在时应返回 ErrVersionMiss，got %v", err)
	}
}

// TestGetDoesNotSwallowServerError 守着"存储故障不等于不存在"：
// 5xx 必须原样暴露，不能被安静地当成"锁是空的"（那样会破坏互斥性）。
func TestGetDoesNotSwallowServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	s := &FirebaseStorage{
		options:     &FirebaseStorageOptions{},
		httpClient:  srv.Client(),
		databaseURL: srv.URL + "/",
		tenantID:    "default",
	}
	_, err := s.Get(context.Background(), "any")
	if err == nil || errors.Is(err, ErrLockNotFound) {
		t.Fatalf("5xx 不能被当作记录不存在，got %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("错误应带上状态码，got %v", err)
	}
}
