package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Jepson-Wang/mini_agent_backend/internal/model"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/ulid"
)

// indexColumns 按顺序返回某个索引的列名。查不到索引返回空切片。
//
// 直接查 pg_index 而不是 pg_indexes.indexdef 做字符串匹配:列序是这里要验的东西,
// (user_id, idempotency_key) 和 (idempotency_key, user_id) 的 indexdef 只差一个顺序,
// 字符串匹配很容易两边都"包含"。
func indexColumns(t *testing.T, table, index string) []string {
	t.Helper()
	var cols []string
	err := testDB.Raw(`
		SELECT a.attname
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_class tc ON tc.oid = i.indrelid
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = tc.oid AND a.attnum = k.attnum
		WHERE tc.relname = ? AND ic.relname = ?
		ORDER BY k.ord`, table, index).Scan(&cols).Error
	if err != nil {
		t.Fatalf("查索引 %s: %v", index, err)
	}
	return cols
}

// 同一个字段 user_id 上要同时有原来的普通索引和新的幂等唯一索引。
//
// GORM 允许一个字段声明多个 index tag,但"允许"不等于"AutoMigrate 真的都建了" ——
// 这条用例锁的就是这件事。少了前者配额的 COUNT 会退化成全表扫;
// 少了后者幂等键就没有唯一约束,并发同键会建出两个任务。
func TestTask_UserIDHasBothIndexes(t *testing.T) {
	if testDB == nil {
		t.Skip("未设置 TEST_DSN,跳过需要数据库的用例")
	}

	normal := indexColumns(t, "tasks", "idx_tasks_user_created")
	if len(normal) != 2 || normal[0] != "user_id" || normal[1] != "created_at" {
		t.Errorf("idx_tasks_user_created 的列 = %v, 期望 [user_id created_at]", normal)
	}

	idem := indexColumns(t, "tasks", "uk_tasks_user_idem")
	if got, want := strings.Join(idem, ","), "user_id,idempotency_key"; got != want {
		t.Fatalf("uk_tasks_user_idem 的列 = %q, 期望 %q", got, want)
	}

	var unique bool
	err := testDB.Raw(`
		SELECT i.indisunique FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE ic.relname = 'uk_tasks_user_idem'`).Scan(&unique).Error
	if err != nil {
		t.Fatalf("查唯一性: %v", err)
	}
	if !unique {
		t.Error("uk_tasks_user_idem 不是唯一索引")
	}
}

func mustTaskWithKey(t *testing.T, r *Repository, sess *model.Session, userID int64, key *string) (*model.Task, error) {
	t.Helper()
	uid, err := ulid.New()
	if err != nil {
		t.Fatalf("生成 task_uid: %v", err)
	}
	task := &model.Task{TaskUID: uid, SessionID: sess.SessionID, UserID: userID, IdempotencyKey: key}
	return task, r.Task.Create(context.Background(), task)
}

func strPtr(s string) *string { return &s }

func TestTaskRepo_GetByIdemKey(t *testing.T) {
	withTx(t, func(t *testing.T, r *Repository) {
		ctx := context.Background()
		u := mustUser(t, r)
		sess := mustSession(t, r, u.ID)

		created, err := mustTaskWithKey(t, r, sess, u.ID, strPtr("key-1"))
		if err != nil {
			t.Fatalf("建任务: %v", err)
		}

		got, err := r.Task.GetByIdemKey(ctx, u.ID, "key-1")
		if err != nil {
			t.Fatalf("GetByIdemKey: %v", err)
		}
		if got.TaskUID != created.TaskUID {
			t.Errorf("task_uid = %s, 期望 %s", got.TaskUID, created.TaskUID)
		}
		if got.IdempotencyKey == nil || *got.IdempotencyKey != "key-1" {
			t.Errorf("IdempotencyKey 没有读回来: %v", got.IdempotencyKey)
		}

		// 键的作用域是用户:别的用户拿同一个键查不到。
		other := mustUser(t, r)
		if _, err := r.Task.GetByIdemKey(ctx, other.ID, "key-1"); !errors.Is(err, model.ErrTaskNotFound) {
			t.Errorf("别的用户查同一个键: 期望 ErrTaskNotFound, 实际 %v", err)
		}
		// 不存在的键。
		if _, err := r.Task.GetByIdemKey(ctx, u.ID, "nope"); !errors.Is(err, model.ErrTaskNotFound) {
			t.Errorf("不存在的键: 期望 ErrTaskNotFound, 实际 %v", err)
		}
	})
}

// 老数据(没有幂等键)是 NULL,PG 的唯一索引允许多个 NULL —— 它们必须能共存,
// 否则上线这一列的那一刻,同一个用户的第二个老任务就插不进去了。
func TestTaskRepo_NullIdemKeysCoexist(t *testing.T) {
	withTx(t, func(t *testing.T, r *Repository) {
		u := mustUser(t, r)
		sess := mustSession(t, r, u.ID)

		for i := 0; i < 3; i++ {
			if _, err := mustTaskWithKey(t, r, sess, u.ID, nil); err != nil {
				t.Fatalf("第 %d 个无键任务: %v", i, err)
			}
		}
	})
}

// 同用户同键第二次插入要翻成 ErrTaskExists(service 靠它走回查)。
//
// 放在用例最后一条语句:唯一约束冲突会让外层事务进入 aborted(25P02),
// 后面的语句全失败。
func TestTaskRepo_DuplicateIdemKey_ErrTaskExists(t *testing.T) {
	withTx(t, func(t *testing.T, r *Repository) {
		u := mustUser(t, r)
		sess := mustSession(t, r, u.ID)

		if _, err := mustTaskWithKey(t, r, sess, u.ID, strPtr("dup")); err != nil {
			t.Fatalf("第一次插入: %v", err)
		}
		if _, err := mustTaskWithKey(t, r, sess, u.ID, strPtr("dup")); !errors.Is(err, model.ErrTaskExists) {
			t.Fatalf("第二次插入: 期望 ErrTaskExists, 实际 %v", err)
		}
	})
}

// 不同用户可以用同一个键(作用域是用户)。
func TestTaskRepo_SameIdemKeyDifferentUsers(t *testing.T) {
	withTx(t, func(t *testing.T, r *Repository) {
		u1 := mustUser(t, r)
		u2 := mustUser(t, r)
		s1 := mustSession(t, r, u1.ID)
		s2 := mustSession(t, r, u2.ID)

		if _, err := mustTaskWithKey(t, r, s1, u1.ID, strPtr("shared")); err != nil {
			t.Fatalf("用户 1: %v", err)
		}
		if _, err := mustTaskWithKey(t, r, s2, u2.ID, strPtr("shared")); err != nil {
			t.Fatalf("用户 2 用同一个键应当可以: %v", err)
		}
	})
}
