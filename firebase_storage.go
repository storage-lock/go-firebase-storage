package firebase_storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/golang-infrastructure/go-iterator"
	"github.com/storage-lock/go-storage"
	storage_lock "github.com/storage-lock/go-storage-lock"
)

var (
	ErrFirebaseURLRequired = errors.New("firebase database URL is required")
	ErrLockNotFound       = storage_lock.ErrLockNotFound
)

// FirebaseStorageOptions 配置 Firebase 存储
type FirebaseStorageOptions struct {
	DatabaseURL string
	HTTPClient  *http.Client
	TenantID    string // 租户 ID，用于数据隔离
}

// FirebaseStorage 基于 Firebase Realtime Database 的存储实现
// 使用 Firebase REST API，无需认证（适用于公开规则配置的数据库）
type FirebaseStorage struct {
	options     *FirebaseStorageOptions
	httpClient  *http.Client
	databaseURL string
	tenantID    string
}

var _ storage.Storage = &FirebaseStorage{}

func NewFirebaseStorage(ctx context.Context, options *FirebaseStorageOptions) (*FirebaseStorage, error) {
	if options == nil {
		return nil, errors.New("options is required")
	}
	if options.DatabaseURL == "" {
		return nil, ErrFirebaseURLRequired
	}

	// 确保 databaseURL 以 / 结尾
	databaseURL := options.DatabaseURL
	if databaseURL[len(databaseURL)-1] != '/' {
		databaseURL += "/"
	}

	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
		}
	}

	tenantID := options.TenantID
	if tenantID == "" {
		// 如果没有提供租户 ID，使用默认前缀
		tenantID = "default"
	}

	s := &FirebaseStorage{
		options:     options,
		httpClient:  httpClient,
		databaseURL: databaseURL,
		tenantID:    tenantID,
	}

	if err := s.Init(ctx); err != nil {
		return nil, err
	}

	return s, nil
}

func (s *FirebaseStorage) GetName() string {
	return "firebase-storage"
}

// Capabilities 如实声明这个实现能提供什么。
//
// Firebase Realtime Database 的 REST API 在这里没有用上 ETag/If-Match 条件 PUT，
// UpdateWithVersion 是"先 GET 再 PUT"，中间存在竞态窗口，因此 **不声明 CapabilityCAS**。
// GetTime 返回的是本机时间，不是可信的跨节点服务端时钟，因此 **不声明 CapabilityReliableTime**。
//
// DeleteWithVersion 同样是"先 GET 校验版本、再无条件 DELETE"，两步之间别人可能已经把
// 记录改成了新版本，删除会把这次新写入一并抹掉。这不是条件删除，所以 **也不声明
// CapabilityAtomicDelete**（此前曾声明，与实现不符，属于虚标）。
//
// 结果是这个后端一个锁相关能力都不具备，NewStorageLock 会拒绝在它上面创建锁，
// 这正是期望行为：宁可不可用，也不要拿一个会误判互斥的存储去承载分布式锁。
func (s *FirebaseStorage) Capabilities() []storage.StorageCapability {
	return []storage.StorageCapability{}
}

func (s *FirebaseStorage) CreateWithVersion(ctx context.Context, lockId string, version storage.Version, lockInformation *storage.LockInformation) error {
	// Firebase 不支持 CreateWithVersion，使用 Set 代替
	lockInformation.Version = version
	return s.Set(ctx, lockId, lockInformation)
}

func (s *FirebaseStorage) Init(ctx context.Context) error {
	// Firebase REST API 不需要显式初始化
	// 通过 ping 测试连接
	testURL := s.databaseURL + ".json"
	req, err := http.NewRequestWithContext(ctx, "GET", testURL, nil)
	if err != nil {
		return err
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to connect to firebase: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("firebase connection failed with status %d", resp.StatusCode)
	}

	return nil
}

func (s *FirebaseStorage) Get(ctx context.Context, lockId string) (string, error) {
	url := s.buildURL(lockId)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return "", ErrLockNotFound
	}

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("firebase get failed with status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	// Firebase REST 对不存在的 key 返回 200 + 字面量 null，而不是 404。
	// 契约要求记录不存在时返回 ErrLockNotFound，这里必须把 null 翻译成它；
	// 否则上层会把 "null" 当成一条存在的记录去反序列化，得到零值 LockInformation。
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || string(trimmed) == "null" {
		return "", ErrLockNotFound
	}

	return string(body), nil
}

func (s *FirebaseStorage) Set(ctx context.Context, lockId string, lockInformation *storage.LockInformation) error {
	url := s.buildURL(lockId)
	body, err := json.Marshal(lockInformation)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, "PUT", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("firebase set failed with status %d", resp.StatusCode)
	}

	return nil
}

func (s *FirebaseStorage) UpdateWithVersion(ctx context.Context, lockId string, exceptedVersion, newVersion storage.Version, lockInformation *storage.LockInformation) error {
	// Firebase 条件更新需要使用条件 PUT
	// 我们先获取当前版本，然后使用条件更新
	current, err := s.Get(ctx, lockId)
	if err != nil {
		if errors.Is(err, ErrLockNotFound) {
			return storage_lock.ErrVersionMiss
		}
		return err
	}

	var currentInfo storage.LockInformation
	if err := json.Unmarshal([]byte(current), &currentInfo); err != nil {
		return err
	}

	if currentInfo.Version != exceptedVersion {
		return storage_lock.ErrVersionMiss
	}

	// 版本匹配，执行更新
	lockInformation.Version = newVersion
	return s.Set(ctx, lockId, lockInformation)
}

func (s *FirebaseStorage) DeleteWithVersion(ctx context.Context, lockId string, exceptedVersion storage.Version, lockInformation *storage.LockInformation) error {
	current, err := s.Get(ctx, lockId)
	if err != nil {
		// 契约：条件写遇到记录不存在，返回 ErrVersionMiss（与"版本不匹配"是同一件事），
		// 不能把哨兵 ErrLockNotFound 直接抛给上层 Free（它只认 ErrVersionMiss）。
		if errors.Is(err, ErrLockNotFound) {
			return storage_lock.ErrVersionMiss
		}
		return err
	}

	var currentInfo storage.LockInformation
	if err := json.Unmarshal([]byte(current), &currentInfo); err != nil {
		return err
	}

	if currentInfo.Version != exceptedVersion {
		return storage_lock.ErrVersionMiss
	}

	// 版本匹配，执行删除
	url := s.buildURL(lockId)
	req, err := http.NewRequestWithContext(ctx, "DELETE", url, nil)
	if err != nil {
		return err
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("firebase delete failed with status %d", resp.StatusCode)
	}

	return nil
}

func (s *FirebaseStorage) Delete(ctx context.Context, lockId string) error {
	url := s.buildURL(lockId)
	req, err := http.NewRequestWithContext(ctx, "DELETE", url, nil)
	if err != nil {
		return err
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		return ErrLockNotFound
	}

	if resp.StatusCode >= 400 {
		return fmt.Errorf("firebase delete failed with status %d", resp.StatusCode)
	}

	return nil
}

func (s *FirebaseStorage) List(ctx context.Context) (iterator.Iterator[*storage.LockInformation], error) {
	// Firebase REST API 不支持直接列出所有键
	// 这里返回一个空迭代器
	return &firebaseIterator{}, nil
}

func (s *FirebaseStorage) Watch(ctx context.Context, lockId string) (<-chan *storage.LockInformation, error) {
	// 决策：Watch 保持 1s 轮询，不实现 SSE（历史遗留的待办已按此结论关闭）。
	// 理由：SSE 走 Firebase 的流式 REST 端点，一条长连接要自己处理断流重连、事件 ID、
	// 鉴权刷新与清理，实现和维护成本远高于收益；轮询 1s 对锁状态通知（探活/让位）已足够。
	// 只有在确需亚秒级通知时才值得引入 SSE，届时单独实现一个 LockWatcher 替换这一行即可，
	// 不影响其它后端。
	return storage.NewPollingLockWatcher(s, 1*time.Second).Watch(ctx, lockId)
}

func (s *FirebaseStorage) Close(ctx context.Context) error {
	// HTTP 客户端不需要显式关闭
	return nil
}

func (s *FirebaseStorage) GetTime(ctx context.Context) (time.Time, error) {
	// Firebase 不提供服务器时间，使用本地时间
	return time.Now(), nil
}

// buildURL 构建 Firebase REST API URL
// 格式: https://database-url.firebaseio.com/tenant-id/lock-id.json
func (s *FirebaseStorage) buildURL(lockId string) string {
	return s.databaseURL + s.tenantID + "/" + lockId + ".json"
}

// firebaseIterator 实现 Iterator
type firebaseIterator struct {
	current int
}

func (i *firebaseIterator) Next() bool {
	return false
}

func (i *firebaseIterator) Value() *storage.LockInformation {
	return nil
}

func (i *firebaseIterator) Error() error {
	return nil
}

func (i *firebaseIterator) Close() error {
	return nil
}
