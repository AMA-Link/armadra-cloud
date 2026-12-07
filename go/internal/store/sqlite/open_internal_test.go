package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestClosePragmaOptimizeReadyVsUnready(t *testing.T) {
	ctx := context.Background()

	t.Run("ready 库应用全部性能 PRAGMA 并在 Close 时安全执行 PRAGMA optimize（且幂等）", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ready.db")
		db, err := Open(ctx, path, Options{Create: true})
		if err != nil {
			t.Fatal(err)
		}
		if !db.ready {
			t.Fatal("Open 成功后 db.ready 应为 true")
		}

		// 验证 prepare 阶段应用的性能与完整性 PRAGMA。
		var journalMode string
		var foreignKeys, synchronous, tempStore, cacheSize, busyTimeout, appID int64
		err = db.read(ctx, func(q *safeConn) error {
			if err := q.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore); err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize); err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
				return err
			}
			return q.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID)
		})
		if err != nil {
			t.Fatal(err)
		}
		if journalMode != "wal" || foreignKeys != 1 || synchronous != 1 || tempStore != 2 || cacheSize != -16000 || busyTimeout != busyTimeoutMs || appID != ApplicationID {
			t.Fatalf("PRAGMA 不符：journal=%q fk=%d sync=%d temp=%d cache=%d busy=%d appID=%#x",
				journalMode, foreignKeys, synchronous, tempStore, cacheSize, busyTimeout, appID)
		}

		if err := db.Close(); err != nil {
			t.Fatalf("ready Close 失败：%v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("重复 Close 应幂等：%v", err)
		}
		if err := db.read(ctx, func(*safeConn) error { return nil }); err != sql.ErrConnDone {
			t.Fatalf("Close 后读应返回 sql.ErrConnDone，实际 %v", err)
		}
	})

	t.Run("unready 库 Close 跳过 PRAGMA optimize，不碰文件也不报错", func(t *testing.T) {
		// 用非 SQLite 垃圾文件构造 ready=false 的 DB（与 prepare 失败时的中间状态一致）。
		path := filepath.Join(t.TempDir(), "not-sqlite.db")
		garbage := []byte("plain text not a sqlite database 0123456789abcdef0123456789abcdef")
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		raw.SetMaxOpenConns(1)
		conn, err := raw.Conn(ctx)
		if err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		db := &DB{path: path, db: raw, conn: conn, q: &safeConn{c: conn}, ready: false}

		// Close 必须跳过 PRAGMA optimize（否则会对非法文件执行写入/解析）并顺利关闭。
		if err := db.Close(); err != nil {
			t.Fatalf("unready Close 失败：%v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("unready 重复 Close 失败：%v", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, garbage) {
			t.Fatal("unready Close 不得改动原文件")
		}
	})

	t.Run("ready 库即使底层 conn 已提前关闭，Close 执行 PRAGMA optimize 也不 panic", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "closed-conn.db")
		db, err := Open(ctx, path, Options{Create: true})
		if err != nil {
			t.Fatal(err)
		}
		// 模拟底层连接提前失效：PRAGMA optimize 返回错误应被安全忽略。
		_ = db.conn.Close()
		if err := db.Close(); err != nil {
			t.Fatalf("Close 应安全完成：%v", err)
		}
	})

	t.Run("并发 Close 在 ready 与 unready 库上都无竞态", func(t *testing.T) {
		for _, ready := range []bool{true, false} {
			path := filepath.Join(t.TempDir(), "race.db")
			var db *DB
			if ready {
				var err error
				db, err = Open(ctx, path, Options{Create: true})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				raw, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				conn, err := raw.Conn(ctx)
				if err != nil {
					_ = raw.Close()
					t.Fatal(err)
				}
				db = &DB{path: path, db: raw, conn: conn, q: &safeConn{c: conn}, ready: false}
			}

			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := db.Close(); err != nil {
						t.Errorf("concurrent Close(ready=%v) err: %v", ready, err)
					}
				}()
			}
			wg.Wait()
		}
	})
}
