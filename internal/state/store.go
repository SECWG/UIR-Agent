package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SECWG/UIR-Agent/internal/protocol"

	bolt "go.etcd.io/bbolt"
)

// Store 管理独占打开的任务库及其私有缓存目录。
type Store struct {
	db  *bolt.DB
	Dir string
}

// Record 保存任务状态。最终结果写入后保持不变，平台确认、传输进度和人工核查只更新相应的状态字段。
type Record struct {
	Run        protocol.Run
	Hash       string
	Phase      string
	Result     *protocol.Result
	Ack        bool
	Abandoned  bool
	Reconciled bool
	Files      map[string]string
	Uploaded   map[string]bool
	Cleaned    bool
	Transfers  map[string]TransferCheckpoint
}

// TransferCheckpoint 只持久化重试和失败状态，避免每次进度变化都写入数据库。
type TransferCheckpoint struct {
	protocol.Transfer
	Attempts uint
}

func PrepareDirectory(dir string) error {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		if _, err = os.Stat(filepath.Join(dir, "state.db")); err != nil {
			for _, entry := range entries {
				if entry.Name() != "identity.json" &&
					entry.Name() != "identity.lock" &&
					entry.Name() != "recovery.pending.json" &&
					entry.Name() != ManagedDirMarker &&
					!strings.HasPrefix(entry.Name(), ".identity-") {
					return errors.New("choose an empty, dedicated agent data directory")
				}
			}
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("data directory must be a real directory")
	}
	return ProtectDirectory(dir)
}

// OpenStore 打开并独占任务库，直到调用 Close 释放锁。
func OpenStore(dir string) (*Store, error) {
	if err := PrepareDirectory(dir); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(dir, "state.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, Dir: dir}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{"identity", "tasks", "history"} {
			if _, e := tx.CreateBucketIfNotExists([]byte(name)); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Joined(id Identity) error {
	id.Joined = true
	return s.SaveIdentity(id)
}

func (s *Store) SaveIdentity(id Identity) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b, e := json.Marshal(id)
		if e != nil {
			return e
		}
		return tx.Bucket([]byte("identity")).Put([]byte("self"), b)
	})
}

func (s *Store) Save(r *Record) error {
	return s.db.Update(func(tx *bolt.Tx) error { return saveRecord(tx, r) })
}

func saveRecord(tx *bolt.Tx, r *Record) error {
	value := *r
	if r.Cleaned {
		if !r.Ack || r.Result == nil || r.Unresolved() {
			return errors.New("cannot archive an unconfirmed task")
		}
		// 平台确认后保留去重所需的请求摘要和原始结果，释放命令内容与传输明细。
		value.Run = protocol.Run{ID: r.Run.ID}
		value.Phase = ""
		value.Files, value.Uploaded, value.Transfers = nil, nil, nil
	}
	b, e := json.Marshal(&value)
	if e != nil {
		return e
	}
	if r.Cleaned {
		if e = tx.Bucket([]byte("history")).Put([]byte(r.Run.ID), b); e != nil {
			return e
		}
		return tx.Bucket([]byte("tasks")).Delete([]byte(r.Run.ID))
	}
	return tx.Bucket([]byte("tasks")).Put([]byte(r.Run.ID), b)
}

func (s *Store) Record(id string) (*Record, error) {
	var record *Record
	err := s.db.View(func(tx *bolt.Tx) error {
		for _, name := range []string{"tasks", "history"} {
			if raw := tx.Bucket([]byte(name)).Get([]byte(id)); raw != nil {
				return json.Unmarshal(raw, &record)
			}
		}
		return nil
	})
	return record, err
}

func (s *Store) PendingRecords() ([]*Record, error) {
	var list []*Record
	err := s.db.Update(func(tx *bolt.Tx) error {
		var archived []*Record
		err := tx.Bucket([]byte("tasks")).ForEach(func(_, v []byte) error {
			var r Record
			if e := json.Unmarshal(v, &r); e != nil {
				return e
			}
			if r.Cleaned {
				archived = append(archived, &r)
			} else {
				list = append(list, &r)
			}
			return nil
		})
		if err != nil {
			return err
		}
		// 遍历结束后再在同一事务内迁移已确认记录，避免游标遍历时改写当前 bucket。
		for _, r := range archived {
			if err := saveRecord(tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	return list, err
}

func (s *Store) CacheBytes() (int64, error) {
	var size int64
	// 数据库文件还包含已确认历史和可复用的页。缓存用量只统计待处理记录和任务文件。
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("tasks")).ForEach(func(k, v []byte) error {
			size += int64(len(k) + len(v))
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	root := filepath.Join(s.Dir, "tasks")
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		// 扫描缓存期间，已确认任务的文件可能已被并发清理。
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected link in data directory")
		}
		if !d.IsDir() {
			i, e := d.Info()
			if errors.Is(e, os.ErrNotExist) {
				return nil
			}
			if e != nil {
				return e
			}
			size += i.Size()
		}
		return nil
	})
	return size, err
}

func (r *Record) Unresolved() bool {
	return r.Result != nil && r.Result.State == "unknown" && !r.Reconciled
}
