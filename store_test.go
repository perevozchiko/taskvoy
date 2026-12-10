package main

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func addTask(t *testing.T, s *Store, title string) Task {
	t.Helper()
	return must[Task](t)(s.Create(t.Context(), Task{Title: title, Criteria: "есть результат"}))
}

func wantStatus(t *testing.T, s *Store, id int64, want Status) Task {
	t.Helper()
	got := must[Task](t)(s.Get(t.Context(), id))
	if got.Status != want {
		t.Fatalf("задача #%d: статус %q, нужен %q", id, got.Status, want)
	}
	return got
}

func TestCriteriaList(t *testing.T) {
	got := Task{Criteria: " раз \n\n  два\n"}.CriteriaList()
	if len(got) != 2 || got[0] != "раз" || got[1] != "два" {
		t.Fatalf("получили %q", got)
	}
}

func TestTakeOldestFirst(t *testing.T) {
	s := newStore(t)
	first, second := addTask(t, s, "первая"), addTask(t, s, "вторая")

	got := must[Task](t)(s.Take(t.Context(), "a", nil))
	if got.ID != first.ID || got.Status != Doing || got.Agent != "a" {
		t.Fatalf("a взял %+v", got)
	}
	if got = must[Task](t)(s.Take(t.Context(), "b", nil)); got.ID != second.ID {
		t.Fatalf("b взял #%d", got.ID)
	}
	if _, err := s.Take(t.Context(), "c", nil); !errors.Is(err, ErrNoTasks) {
		t.Fatalf("ждали ErrNoTasks, получили %v", err)
	}
}

func TestTakeReturnsOwnUnfinishedTask(t *testing.T) {
	s := newStore(t)
	first := addTask(t, s, "первая")
	addTask(t, s, "вторая")
	must[Task](t)(s.Take(t.Context(), "a", nil))
	second := must[Task](t)(s.Take(t.Context(), "a", []int64{first.ID}))
	// Первая снова свободна и стоит раньше, но начатое важнее.
	if again := must[Task](t)(s.Take(t.Context(), "a", nil)); again.ID != second.ID {
		t.Fatalf("вместо своей #%d получил #%d", second.ID, again.ID)
	}
}

func TestTakeSkip(t *testing.T) {
	s := newStore(t)
	first, second := addTask(t, s, "первая"), addTask(t, s, "вторая")
	must[Task](t)(s.Take(t.Context(), "a", nil))

	got := must[Task](t)(s.Take(t.Context(), "a", []int64{first.ID}))
	if got.ID != second.ID {
		t.Fatalf("взял #%d", got.ID)
	}
	if back := wantStatus(t, s, first.ID, Todo); back.Agent != "" {
		t.Fatalf("за свободной задачей остался %q", back.Agent)
	}
	// Отказаться можно только от своей задачи.
	if _, err := s.Take(t.Context(), "b", []int64{first.ID, second.ID}); !errors.Is(err, ErrNoTasks) {
		t.Fatal(err)
	}
	wantStatus(t, s, second.ID, Doing)
}

func TestTakeSkipWithNothingElseStillReleases(t *testing.T) {
	s := newStore(t)
	task := addTask(t, s, "одна")
	must[Task](t)(s.Take(t.Context(), "a", nil))
	if _, err := s.Take(t.Context(), "a", []int64{task.ID}); !errors.Is(err, ErrNoTasks) {
		t.Fatal(err)
	}
	wantStatus(t, s, task.ID, Todo)
}

func TestTakeConcurrent(t *testing.T) {
	s := newStore(t)
	const n = 20
	for range n {
		addTask(t, s, "задача")
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		taken = map[int64]string{}
	)
	for i := range n {
		wg.Go(func() {
			agent := string(rune('a' + i))
			task, err := s.Take(t.Context(), agent, nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if other, dup := taken[task.ID]; dup {
				t.Errorf("задачу #%d взяли и %s, и %s", task.ID, other, agent)
			}
			taken[task.ID] = agent
		})
	}
	wg.Wait()
	if len(taken) != n {
		t.Fatalf("разобрали %d задач из %d", len(taken), n)
	}
}

func TestSubmitOnlyOwnTask(t *testing.T) {
	s := newStore(t)
	task := addTask(t, s, "задача")
	if _, err := s.Submit(t.Context(), "a", task.ID, "готово"); !errors.Is(err, ErrNotYours) {
		t.Fatalf("сдал невзятую: %v", err)
	}
	must[Task](t)(s.Take(t.Context(), "a", nil))
	if _, err := s.Submit(t.Context(), "b", task.ID, "готово"); !errors.Is(err, ErrNotYours) {
		t.Fatalf("сдал чужую: %v", err)
	}
	must[Task](t)(s.Submit(t.Context(), "a", task.ID, "готово"))
	if _, err := s.Submit(t.Context(), "a", task.ID, "ещё раз"); !errors.Is(err, ErrNotYours) {
		t.Fatalf("сдал дважды: %v", err)
	}
	if got := wantStatus(t, s, task.ID, Review); got.Result != "готово" {
		t.Fatalf("отчёт %q", got.Result)
	}
}

func submitted(t *testing.T, s *Store) Task {
	t.Helper()
	task := addTask(t, s, "задача")
	must[Task](t)(s.Take(t.Context(), "a", nil))
	return must[Task](t)(s.Submit(t.Context(), "a", task.ID, "отчёт 1"))
}

func TestRejectThenHandToHuman(t *testing.T) {
	s := newStore(t)
	task := submitted(t, s)
	for i := 1; i < maxAttempts; i++ {
		must[Task](t)(s.Reject(t.Context(), task, "мало"))
		got := wantStatus(t, s, task.ID, Doing)
		if got.Agent != "a" || got.Attempts != i || got.Review != "мало" {
			t.Fatalf("после возврата %d: %+v", i, got)
		}
		task = must[Task](t)(s.Submit(t.Context(), "a", task.ID, task.Result+"+"))
	}
	must[Task](t)(s.Reject(t.Context(), task, "мало"))
	wantStatus(t, s, task.ID, Review)
	if left := must[[]Task](t)(s.PendingReviews(t.Context())); len(left) != 0 {
		t.Fatalf("задача снова попала к проверяющему: %+v", left)
	}

	// Человек вернул в очередь: счёт попыток начинается заново.
	task.Status = Todo
	if got := must[Task](t)(s.Edit(t.Context(), task, Review)); got.Attempts != 0 || got.Agent != "" {
		t.Fatalf("после правки: %+v", got)
	}
}

func TestStaleVerdictIgnored(t *testing.T) {
	s := newStore(t)
	old := submitted(t, s)

	// Пока шла проверка, человек вернул задачу, и агент сдал её заново.
	edit := old
	edit.Status = Doing
	must[Task](t)(s.Edit(t.Context(), edit, Review))
	must[Task](t)(s.Submit(t.Context(), "a", old.ID, "отчёт 2"))

	if _, err := s.Accept(t.Context(), old, "ок"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("приняли по старому отчёту: %v", err)
	}
	if _, err := s.Reject(t.Context(), old, "нет"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("вернули по старому отчёту: %v", err)
	}
	wantStatus(t, s, old.ID, Review)
}

func TestEditKeepsStatusMovedByAgent(t *testing.T) {
	s := newStore(t)
	form := addTask(t, s, "старое")              // человек открыл форму: «в очереди»
	must[Task](t)(s.Take(t.Context(), "a", nil)) // агент тем временем взял задачу

	form.Title = "новое"
	got := must[Task](t)(s.Edit(t.Context(), form, Todo))
	if got.Title != "новое" || got.Status != Doing || got.Agent != "a" {
		t.Fatalf("правка затёрла работу агента: %+v", got)
	}
}

func TestAgentKeys(t *testing.T) {
	s := newStore(t)
	key := must[string](t)(s.AddAgent(t.Context(), "a"))
	if name := must[string](t)(s.AgentByKey(t.Context(), key)); name != "a" {
		t.Fatalf("имя %q", name)
	}
	for _, bad := range []string{"", "tv_wrong", hashKey(key)} {
		if _, err := s.AgentByKey(t.Context(), bad); !errors.Is(err, ErrNoAgent) {
			t.Errorf("ключ %q: %v", bad, err)
		}
	}
	if _, err := s.AddAgent(t.Context(), "a"); err == nil {
		t.Error("завели двух агентов с одним именем")
	}
	if names := must[[]string](t)(s.Agents(t.Context())); len(names) != 1 {
		t.Errorf("список %q", names)
	}
}

func TestRemoveAgentFreesTasks(t *testing.T) {
	s := newStore(t)
	key := must[string](t)(s.AddAgent(t.Context(), "a"))
	onReview := submitted(t, s)
	doing := addTask(t, s, "вторая")
	must[Task](t)(s.Take(t.Context(), "a", nil))

	if err := s.RemoveAgent(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AgentByKey(t.Context(), key); !errors.Is(err, ErrNoAgent) {
		t.Fatal("ключ ещё работает")
	}
	wantStatus(t, s, doing.ID, Todo)
	// Проверку задача проходит, но возвращать её уже некому — только в очередь.
	must[Task](t)(s.Reject(t.Context(), onReview, "мало"))
	wantStatus(t, s, onReview.ID, Todo)

	if err := s.RemoveAgent(t.Context(), "a"); !errors.Is(err, ErrNoAgent) {
		t.Fatal(err)
	}
}

func TestDataSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s := must[*Store](t)(OpenStore(path))
	task := addTask(t, s, "задача")
	s.Close()

	s = must[*Store](t)(OpenStore(path))
	defer s.Close()
	if got := must[Task](t)(s.Get(t.Context(), task.ID)); got != task {
		t.Fatalf("было %+v, стало %+v", task, got)
	}
}
