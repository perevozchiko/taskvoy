package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Status string

const (
	Todo   Status = "todo"   // ждёт исполнителя
	Doing  Status = "doing"  // агент работает
	Review Status = "review" // сдано, ждёт проверки
	Done   Status = "done"   // принято
)

// maxAttempts — после стольких возвратов подряд задачу решает человек,
// чтобы исполнитель и проверяющий не гоняли её по кругу бесконечно.
const maxAttempts = 3

var (
	ErrNotFound = errors.New("задача не найдена")
	ErrNoTasks  = errors.New("свободных задач нет")
	ErrNotYours = errors.New("задача не у вас в работе")
	ErrNoAgent  = errors.New("такого агента нет")
)

type Task struct {
	ID          int64
	Title       string
	Description string
	Criteria    string // по одному критерию на строку
	Status      Status
	Author      string // кто поставил: человек или имя агента
	Agent       string // кто выполняет
	Result      string // последний сданный отчёт
	Review      string // последнее заключение проверяющего
	Attempts    int    // сколько раз подряд вернули
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// CriteriaList возвращает критерии без пустых строк.
func (t Task) CriteriaList() []string {
	var list []string
	for _, line := range strings.Split(t.Criteria, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			list = append(list, line)
		}
	}
	return list
}

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	title       TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	criteria    TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT 'todo' CHECK (status IN ('todo','doing','review','done')),
	author      TEXT NOT NULL DEFAULT '',
	agent       TEXT NOT NULL DEFAULT '',
	result      TEXT NOT NULL DEFAULT '',
	review      TEXT NOT NULL DEFAULT '',
	attempts    INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS tasks_status ON tasks (status);
CREATE TABLE IF NOT EXISTS agents (
	name     TEXT PRIMARY KEY,
	key_hash TEXT NOT NULL UNIQUE
);`

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+
		"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	// Одно соединение: записи идут строго по очереди.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("база %s: %w", path, err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

const taskColumns = `id, title, description, criteria, status, author, agent,
	result, review, attempts, created_at, updated_at`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var created, updated int64
	err := row.Scan(&t.ID, &t.Title, &t.Description, &t.Criteria, &t.Status, &t.Author, &t.Agent,
		&t.Result, &t.Review, &t.Attempts, &created, &updated)
	t.CreatedAt, t.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return t, err
}

// one выполняет запрос, возвращающий одну задачу; если строк нет — отдаёт missing.
func (s *Store) one(ctx context.Context, missing error, query string, args ...any) (Task, error) {
	t, err := scanTask(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, missing
	}
	return t, err
}

func (s *Store) many(ctx context.Context, query string, args ...any) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func (s *Store) Create(ctx context.Context, t Task) (Task, error) {
	now := time.Now().Unix()
	return s.one(ctx, ErrNotFound, `
		INSERT INTO tasks (title, description, criteria, author, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING `+taskColumns,
		t.Title, t.Description, t.Criteria, t.Author, now, now)
}

func (s *Store) Get(ctx context.Context, id int64) (Task, error) {
	return s.one(ctx, ErrNotFound, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
}

func (s *Store) List(ctx context.Context) ([]Task, error) {
	return s.many(ctx, `SELECT `+taskColumns+` FROM tasks ORDER BY updated_at DESC, id DESC`)
}

// Edit сохраняет правку человека. was — статус, который человек видел в форме:
// если он его не менял, статус в базе не трогаем, ведь агент мог сдвинуть задачу,
// пока форма была открыта.
func (s *Store) Edit(ctx context.Context, t Task, was Status) (Task, error) {
	return s.one(ctx, ErrNotFound, `
		UPDATE tasks SET
			title = ?1, description = ?2, criteria = ?3, updated_at = ?4,
			status   = CASE WHEN ?5 <> ?6 THEN ?5 ELSE status END,
			attempts = CASE WHEN ?5 <> ?6 THEN 0 ELSE attempts END,
			agent    = CASE WHEN ?5 <> ?6 AND ?5 = 'todo' THEN '' ELSE agent END
		WHERE id = ?7 RETURNING `+taskColumns,
		t.Title, t.Description, t.Criteria, time.Now().Unix(), t.Status, was, t.ID)
}

// Take отдаёт агенту задачу: сначала его же незаконченную (например, возвращённую
// с замечаниями), иначе самую старую свободную. Задачи из skip агент брать не хочет:
// если такая у него в работе, она возвращается в очередь.
func (s *Store) Take(ctx context.Context, agent string, skip []int64) (Task, error) {
	if skip == nil {
		skip = []int64{} // иначе получится JSON null, и NOT IN отсечёт все строки
	}
	skipJSON, err := json.Marshal(skip)
	if err != nil {
		return Task{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()

	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'todo', agent = '', updated_at = ?
		WHERE status = 'doing' AND agent = ? AND id IN (SELECT value FROM json_each(?))`,
		now, agent, string(skipJSON)); err != nil {
		return Task{}, err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, `
		UPDATE tasks SET status = 'doing', agent = ?1, updated_at = ?2
		WHERE id = (
			SELECT id FROM tasks
			WHERE (status = 'todo' OR (status = 'doing' AND agent = ?1))
			  AND id NOT IN (SELECT value FROM json_each(?3))
			ORDER BY status = 'doing' DESC, id LIMIT 1
		) RETURNING `+taskColumns, agent, now, string(skipJSON)))
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	if missing {
		return Task{}, ErrNoTasks
	}
	return t, nil
}

func (s *Store) Submit(ctx context.Context, agent string, id int64, result string) (Task, error) {
	return s.one(ctx, ErrNotYours, `
		UPDATE tasks SET status = 'review', result = ?, updated_at = ?
		WHERE id = ? AND agent = ? AND status = 'doing' RETURNING `+taskColumns,
		result, time.Now().Unix(), id, agent)
}

// PendingReviews — сданные задачи, которые ещё может проверить агент-проверяющий.
func (s *Store) PendingReviews(ctx context.Context) ([]Task, error) {
	return s.many(ctx, `SELECT `+taskColumns+` FROM tasks
		WHERE status = 'review' AND result <> '' AND attempts < ? ORDER BY id`, maxAttempts)
}

// Условие «тот же отчёт» в трёх методах ниже не даёт устаревшему заключению
// попасть на задачу, которую за время проверки сдвинули или сдали заново.

func (s *Store) Accept(ctx context.Context, t Task, review string) (Task, error) {
	return s.one(ctx, ErrNotFound, `
		UPDATE tasks SET status = 'done', review = ?, updated_at = ?
		WHERE id = ? AND status = 'review' AND result = ? RETURNING `+taskColumns,
		review, time.Now().Unix(), t.ID, t.Result)
}

// Reject возвращает задачу исполнителю, а после maxAttempts возвратов оставляет
// её на проверке у человека.
func (s *Store) Reject(ctx context.Context, t Task, review string) (Task, error) {
	return s.one(ctx, ErrNotFound, `
		UPDATE tasks SET attempts = attempts + 1, review = ?, updated_at = ?,
			status = CASE WHEN attempts + 1 >= ? THEN 'review'
			              WHEN agent = '' THEN 'todo' ELSE 'doing' END
		WHERE id = ? AND status = 'review' AND result = ? RETURNING `+taskColumns,
		review, time.Now().Unix(), maxAttempts, t.ID, t.Result)
}

// Escalate оставляет задачу на проверке у человека.
func (s *Store) Escalate(ctx context.Context, t Task, review string) (Task, error) {
	return s.one(ctx, ErrNotFound, `
		UPDATE tasks SET attempts = ?, review = ?, updated_at = ?
		WHERE id = ? AND status = 'review' AND result = ? RETURNING `+taskColumns,
		maxAttempts, review, time.Now().Unix(), t.ID, t.Result)
}

// Ключи случайные и длинные, поэтому для хранения хватает обычного SHA-256.
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// AddAgent заводит агента и возвращает его ключ. Ключ показывается один раз.
func (s *Store) AddAgent(ctx context.Context, name string) (string, error) {
	key := "tv_" + rand.Text()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO agents (name, key_hash) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, hashKey(key))
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("агент %q уже есть", name)
	}
	return key, nil
}

// RemoveAgent отзывает ключ и возвращает незаконченные задачи агента в очередь.
func (s *Store) RemoveAgent(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoAgent
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET agent = '', updated_at = ?,
			status = CASE status WHEN 'doing' THEN 'todo' ELSE status END
		WHERE agent = ? AND status <> 'done'`, time.Now().Unix(), name); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Agents(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM agents ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *Store) AgentByKey(ctx context.Context, key string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM agents WHERE key_hash = ?`, hashKey(key)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoAgent
	}
	return name, err
}
