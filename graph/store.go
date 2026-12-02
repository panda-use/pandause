package graph

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/wileai/stategraph-mcp/driver"
	_ "modernc.org/sqlite"
)

const (
	DeterministicSim = 0.95
	FuzzySim         = 0.75
)

type State struct {
	ID          int64
	App         string
	Fingerprint string
	DHash       string
	Overlay     bool
	Name        string
	Anchors     []string
}

type RecipeStep struct {
	App         string  `json:"app,omitempty"`
	URL         string  `json:"url,omitempty"`
	Action      string  `json:"action"`
	Locator     string  `json:"locator,omitempty"`
	ToLocator   string  `json:"to_locator,omitempty"`
	Role        string  `json:"role,omitempty"`
	Label       string  `json:"label,omitempty"`
	ParamSlot   string  `json:"param_slot,omitempty"`
	MatchBy     string  `json:"match_by,omitempty"`
	Input       string  `json:"input,omitempty"`
	X           float64 `json:"x,omitempty"`
	Y           float64 `json:"y,omitempty"`
	ToX         float64 `json:"to_x,omitempty"`
	ToY         float64 `json:"to_y,omitempty"`
	DeltaY      int     `json:"delta_y,omitempty"`
	StateID     int64   `json:"state_id,omitempty"`
	NextStateID int64   `json:"next_state_id,omitempty"`
}

type Recipe struct {
	App     string       `json:"app"`
	Goal    string       `json:"goal"`
	Steps   []RecipeStep `json:"steps"`
	Success int          `json:"success_count"`
	Failure int          `json:"failure_count"`
}

type Stats struct {
	App         string   `json:"app"`
	States      int      `json:"states"`
	Transitions int      `json:"transitions"`
	Recipes     int      `json:"recipes"`
	Goals       []string `json:"goals"`
}

type Store struct {
	db          *sql.DB
	writes      chan func()
	done        chan struct{}
	closeOnce   sync.Once
	mu          sync.RWMutex
	dataVersion int64
	byFP        map[string]State
	byApp       map[string][]State
	byID        map[int64]State
}

const schema = `
CREATE TABLE IF NOT EXISTS states (
	id INTEGER PRIMARY KEY, app TEXT NOT NULL, fingerprint TEXT NOT NULL,
	dhash TEXT NOT NULL DEFAULT '', overlay INTEGER NOT NULL DEFAULT 0,
	name TEXT NOT NULL DEFAULT '', anchors TEXT NOT NULL DEFAULT '[]',
	visits INTEGER NOT NULL DEFAULT 1, updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (app, fingerprint)
);
CREATE TABLE IF NOT EXISTS dismisses (
	app TEXT NOT NULL, state_id INTEGER NOT NULL, step TEXT NOT NULL,
	success_count INTEGER NOT NULL DEFAULT 1, failure_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (app, state_id)
);
CREATE TABLE IF NOT EXISTS recipes (
	app TEXT NOT NULL, goal TEXT NOT NULL, steps TEXT NOT NULL DEFAULT '[]',
	success_count INTEGER NOT NULL DEFAULT 0, failure_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (app, goal)
);
CREATE TABLE IF NOT EXISTS transitions (
	id INTEGER PRIMARY KEY, app TEXT NOT NULL, from_state INTEGER NOT NULL,
	to_state INTEGER NOT NULL, step TEXT NOT NULL,
	success_count INTEGER NOT NULL DEFAULT 1, failure_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (app, from_state, to_state, step)
);`

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{
		db: db, writes: make(chan func()), done: make(chan struct{}),
		byFP: map[string]State{}, byApp: map[string][]State{}, byID: map[int64]State{},
	}
	go func() {
		for f := range s.writes {
			f()
		}
		close(s.done)
	}()
	s.reloadCache()
	return s, nil
}

func (s *Store) Close() {
	s.closeOnce.Do(func() {
		close(s.writes)
		<-s.done
		s.db.Close()
	})
}

func (s *Store) write(f func()) {
	done := make(chan struct{})
	s.writes <- func() { f(); close(done) }
	<-done
}

func (s *Store) exec(query string, args ...any) {
	s.write(func() {
		if _, err := s.db.Exec(query, args...); err != nil {
			slog.Error("db exec", "err", err)
		}
	})
}

func (s *Store) syncCache() {
	var v int64
	_ = s.db.QueryRow("PRAGMA data_version").Scan(&v)
	if v == 0 {
		return
	}
	s.mu.RLock()
	same := v == s.dataVersion
	s.mu.RUnlock()
	if !same {
		s.reloadCache()
	}
}

func (s *Store) reloadCache() {
	var ver int64
	_ = s.db.QueryRow("PRAGMA data_version").Scan(&ver)
	rows, err := s.db.Query("SELECT id, app, fingerprint, dhash, overlay, name, anchors FROM states ORDER BY id")
	if err != nil {
		slog.Error("load states", "err", err)
		return
	}
	defer rows.Close()
	byFP, byApp, byID := map[string]State{}, map[string][]State{}, map[int64]State{}
	for rows.Next() {
		var st State
		var overlay int
		var anchorsJSON string
		if rows.Scan(&st.ID, &st.App, &st.Fingerprint, &st.DHash, &overlay, &st.Name, &anchorsJSON) != nil {
			continue
		}
		st.Overlay = overlay != 0
		_ = json.Unmarshal([]byte(anchorsJSON), &st.Anchors)
		byFP[st.App+"|"+st.Fingerprint] = st
		byApp[st.App] = append(byApp[st.App], st)
		byID[st.ID] = st
	}
	s.mu.Lock()
	s.byFP, s.byApp, s.byID, s.dataVersion = byFP, byApp, byID, ver
	s.mu.Unlock()
}

func (s *Store) StateByID(id int64) (State, bool) {
	s.syncCache()
	s.mu.RLock()
	st, ok := s.byID[id]
	s.mu.RUnlock()
	return st, ok
}

func stateSim(aAnchors []string, aDHash string, b State) float64 {
	if len(aAnchors) >= 3 && len(b.Anchors) >= 3 {
		return Jaccard(aAnchors, b.Anchors)
	}
	if aDHash != "" && b.DHash != "" {
		return HammingSim(aDHash, b.DHash)
	}
	if len(aAnchors) > 0 && len(b.Anchors) > 0 {
		return Jaccard(aAnchors, b.Anchors)
	}
	return 0
}

func (s *Store) StateSim(live State, targetID int64) float64 {
	if targetID == 0 {
		return 0
	}
	if live.ID != 0 && live.ID == targetID {
		return 1.0
	}
	target, ok := s.StateByID(targetID)
	if !ok {
		return 0
	}
	return stateSim(live.Anchors, live.DHash, target)
}

func (s *Store) Match(app string, screen driver.Screen) (State, float64, bool) {
	s.syncCache()
	anchors, fp, dhash := Anchors(screen.Elements), Fingerprint(screen.Elements), DHash(screen.ImagePNG)
	s.mu.RLock()
	if len(anchors) > 0 {
		if exact, ok := s.byFP[app+"|"+fp]; ok {
			s.mu.RUnlock()
			return exact, 1.0, true
		}
	}
	candidates := slices.Clone(s.byApp[app])
	s.mu.RUnlock()

	var best State
	bestSim := 0.0
	for _, st := range candidates {
		if st.Overlay != screen.Overlay {
			continue
		}
		if sim := stateSim(anchors, dhash, st); sim > bestSim {
			best, bestSim = st, sim
		}
	}
	floor := FuzzySim
	if len(anchors) < 3 && dhash != "" {
		floor = 0.80
	}
	if bestSim < floor {
		return State{}, bestSim, false
	}
	return best, bestSim, true
}

func Jaccard(a, b []string) float64 {
	shared, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			shared++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	if union := len(a) + len(b) - shared; union > 0 {
		return float64(shared) / float64(union)
	}
	return 0
}

func (s *Store) PutState(app string, screen driver.Screen) (State, error) {
	anchors, fp, dhash := Anchors(screen.Elements), Fingerprint(screen.Elements), DHash(screen.ImagePNG)
	if len(anchors) == 0 && dhash != "" {
		fp = "v:" + dhash
	}
	name := cmp.Or(SanitizeURL(screen.URL), app)
	anchorsJSON, _ := json.Marshal(anchors)
	overlayInt := 0
	if screen.Overlay {
		overlayInt = 1
	}
	st := State{App: app, Fingerprint: fp, DHash: dhash, Overlay: screen.Overlay, Name: name, Anchors: anchors}
	var err error
	s.write(func() {
		err = s.db.QueryRow(`INSERT INTO states (app, fingerprint, dhash, overlay, name, anchors)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (app, fingerprint) DO UPDATE SET
				dhash = CASE WHEN excluded.dhash != '' THEN excluded.dhash ELSE states.dhash END,
				name = CASE WHEN excluded.name != '' THEN excluded.name ELSE states.name END,
				visits = states.visits + 1, updated_at = CURRENT_TIMESTAMP
			RETURNING id`,
			st.App, st.Fingerprint, st.DHash, overlayInt, st.Name, string(anchorsJSON)).Scan(&st.ID)
	})
	if err != nil {
		return st, err
	}
	s.mu.Lock()
	s.byFP[st.App+"|"+st.Fingerprint] = st
	s.byID[st.ID] = st
	list := s.byApp[st.App]
	if idx := slices.IndexFunc(list, func(x State) bool { return x.ID == st.ID }); idx >= 0 {
		list[idx] = st
	} else {
		s.byApp[st.App] = append(list, st)
	}
	s.mu.Unlock()
	return st, nil
}

func (s *Store) GetRecipe(app, goal string) (Recipe, bool) {
	var rec Recipe
	var raw string
	err := s.db.QueryRow("SELECT app, goal, steps, success_count, failure_count FROM recipes WHERE app = ? AND goal = ?", app, SanitizeGoal(goal)).
		Scan(&rec.App, &rec.Goal, &raw, &rec.Success, &rec.Failure)
	if err != nil || json.Unmarshal([]byte(raw), &rec.Steps) != nil || len(rec.Steps) == 0 {
		return Recipe{}, false
	}
	return rec, true
}

func (s *Store) HasRecipe(app, goal string) bool {
	_, ok := s.GetRecipe(app, goal)
	return ok
}

func (s *Store) PutRecipe(app, goal string, steps []RecipeStep, params map[string]string) ([]RecipeStep, error) {
	clean := make([]RecipeStep, 0, len(steps))
	for _, st := range steps {
		if cs := SanitizeRecipeStep(st, params); cs.Action != "" {
			clean = append(clean, cs)
		}
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	s.write(func() {
		_, err = s.db.Exec(`INSERT INTO recipes (app, goal, steps, success_count, failure_count)
			VALUES (?, ?, ?, 1, 0)
			ON CONFLICT (app, goal) DO UPDATE SET
				steps = excluded.steps, success_count = recipes.success_count + 1,
				failure_count = 0, updated_at = CURRENT_TIMESTAMP`,
			app, SanitizeGoal(goal), string(raw))
	})
	return clean, err
}

func (s *Store) SucceedRecipe(app, goal string) {
	s.exec("UPDATE recipes SET success_count = success_count + 1, updated_at = CURRENT_TIMESTAMP WHERE app = ? AND goal = ?", app, SanitizeGoal(goal))
}

func (s *Store) FailRecipe(app, goal string) {
	s.exec("UPDATE recipes SET failure_count = failure_count + 1, updated_at = CURRENT_TIMESTAMP WHERE app = ? AND goal = ?", app, SanitizeGoal(goal))
}

func (s *Store) PutDismiss(app string, stateID int64, step RecipeStep) {
	clean := SanitizeRecipeStep(step, nil)
	if stateID == 0 || clean.Action == "" {
		return
	}
	raw, _ := json.Marshal(clean)
	s.exec(`INSERT INTO dismisses (app, state_id, step, success_count, failure_count)
		VALUES (?, ?, ?, 1, 0)
		ON CONFLICT (app, state_id) DO UPDATE SET
			step = excluded.step, success_count = dismisses.success_count + 1,
			failure_count = 0, updated_at = CURRENT_TIMESTAMP`, app, stateID, string(raw))
}

func (s *Store) Dismiss(app string, stateID int64) (RecipeStep, bool) {
	if stateID == 0 {
		return RecipeStep{}, false
	}
	var raw string
	var okCnt, failCnt int
	if err := s.db.QueryRow("SELECT step, success_count, failure_count FROM dismisses WHERE app = ? AND state_id = ?", app, stateID).Scan(&raw, &okCnt, &failCnt); err != nil || okCnt <= failCnt {
		return RecipeStep{}, false
	}
	var step RecipeStep
	if json.Unmarshal([]byte(raw), &step) != nil || step.Action == "" {
		return RecipeStep{}, false
	}
	return step, true
}

func (s *Store) FailDismiss(app string, stateID int64) {
	if stateID != 0 {
		s.exec("UPDATE dismisses SET failure_count = failure_count + 1, updated_at = CURRENT_TIMESTAMP WHERE app = ? AND state_id = ?", app, stateID)
	}
}

func (s *Store) Stats(app string) []Stats {
	var apps []string
	if app != "" {
		apps = []string{app}
	} else if rows, err := s.db.Query("SELECT app FROM states UNION SELECT app FROM transitions UNION SELECT app FROM recipes ORDER BY app"); err == nil {
		defer rows.Close()
		for rows.Next() {
			var a string
			if rows.Scan(&a) == nil {
				apps = append(apps, a)
			}
		}
	}
	out := make([]Stats, 0, len(apps))
	for _, a := range apps {
		st := Stats{App: a}
		_ = s.db.QueryRow("SELECT count(*) FROM states WHERE app = ?", a).Scan(&st.States)
		_ = s.db.QueryRow("SELECT count(*) FROM transitions WHERE app = ?", a).Scan(&st.Transitions)
		_ = s.db.QueryRow("SELECT count(*) FROM recipes WHERE app = ?", a).Scan(&st.Recipes)
		if rows, err := s.db.Query("SELECT goal, steps FROM recipes WHERE app = ? ORDER BY goal", a); err == nil {
			for rows.Next() {
				var g, raw string
				if rows.Scan(&g, &raw) == nil {
					var steps []RecipeStep
					_ = json.Unmarshal([]byte(raw), &steps)
					var slots []string
					for _, sp := range steps {
						if sp.ParamSlot != "" {
							slots = append(slots, sp.ParamSlot)
						}
					}
					slices.Sort(slots)
					if slots = slices.Compact(slots); len(slots) > 0 {
						g += "(" + strings.Join(slots, ",") + ")"
					}
					st.Goals = append(st.Goals, g)
				}
			}
			rows.Close()
		}
		out = append(out, st)
	}
	return out
}

func (s *Store) Reset(app string) {
	s.write(func() {
		for _, tbl := range []string{"recipes", "transitions", "dismisses", "states"} {
			if app == "" {
				_, _ = s.db.Exec("DELETE FROM " + tbl)
			} else {
				_, _ = s.db.Exec("DELETE FROM "+tbl+" WHERE app = ?", app)
			}
		}
	})
	s.reloadCache()
}
