package scenarios

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"incident-lab/platform/scenario"
)

// Контракт сюжета, проверяется без виртуалок. Пустая нагрузка уронила бы сервер со
// всеми стендами, а сюжет без ложных починок не доказывает, что проверку нельзя обойти.
func TestContract(t *testing.T) {
	seen := map[string]bool{}
	for _, sc := range All() {
		t.Run(sc.ID, func(t *testing.T) {
			if sc.ID == "" || seen[sc.ID] {
				t.Fatalf("ID пуст или повторяется: %q", sc.ID)
			}
			seen[sc.ID] = true
			checkFiles(t, sc.ID)
			checkTier(t, sc.ID, sc.Tier)
			checkActions(t, sc.ID)
			checkTexts(t, sc)
			checkDebrief(t, sc)
			checkLoad(t, sc.Load)
			if sc.Rise != nil {
				checkLoad(t, sc.Rise.Load)
				if sc.Rise.After <= 0 {
					t.Error("у подъёма нагрузки нет срока")
				}
			}
			checkAlert(t, sc.Alert, sc.Metric)
			if sc.Metric != nil {
				checkAction(t, sc.ID, sc.Metric.Action)
			}
			if sc.Fault != nil {
				if sc.Fault.After <= 0 {
					t.Error("у сбоя по расписанию нет срока After")
				}
				if sc.Fault.Every < 0 {
					t.Error("у сбоя по расписанию отрицательный период Every")
				}
				checkAction(t, sc.ID, sc.Fault.Action)
			}
			checkChecks(t, sc)
			checkGoroutines(t, sc.ID)
			checkRepairs(t, sc)
			checkReference(t, sc)
		})
	}
}

// checkTier держит инвариант ADR 0014: допустимы только именованные тиры каркаса,
// а сюжеты с cgroup MEMORY_MAX не могут использовать small (512 MiB RAM).
func checkTier(t *testing.T, id string, tier scenario.Tier) {
	t.Helper()
	switch tier {
	case "", scenario.TierSmall, scenario.TierStandard, scenario.TierLarge:
	default:
		t.Errorf("неизвестный тир ресурсов %q", tier)
	}
	if tier == scenario.TierSmall {
		b, err := os.ReadFile(filepath.Join(id, "image/service.env"))
		if err == nil && strings.Contains(string(b), "MEMORY_MAX=") {
			t.Errorf("сюжет с MEMORY_MAX не может использовать тир %q (ADR 0014)", tier)
		}
	}
}

// Действие сюжета не подменяет общее действие каркаса: lab-setup копирует их в один каталог.
func checkActions(t *testing.T, id string) {
	t.Helper()
	own, _ := os.ReadDir(filepath.Join(id, "image/actions"))
	for _, e := range own {
		if _, err := os.Stat(filepath.Join("../platform/guest/actions", e.Name())); err == nil {
			t.Errorf("действие %s есть и в каркасе (platform/guest/actions)", e.Name())
		}
	}
}

// actionName — имена, которые агент исполняет (actionName в platform/cmd/labagent).
var actionName = regexp.MustCompile(`^[a-z0-9-]+$`)

// Действие, которое зовёт каркас, лежит у сюжета или в каркасе: опечатка иначе молча
// оставила бы график пустым, а алерт — без замеров.
func checkAction(t *testing.T, id, name string) {
	t.Helper()
	// Агент отвечает «bad action» на имя вне этого набора, а опрос молча пропускает ошибки.
	if !actionName.MatchString(name) {
		t.Errorf("имя действия %q: агент примет только %s", name, actionName)
	}
	for _, dir := range []string{filepath.Join(id, "image/actions"), "../platform/guest/actions"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil {
			if st.Mode()&0o111 == 0 {
				t.Errorf("действие %s не исполняемое", name)
			}
			return
		}
	}
	t.Errorf("нет действия %s", name)
}

func checkFiles(t *testing.T, id string) {
	t.Helper()
	for _, f := range []string{"image/Dockerfile", "image/boot", "image/service.env"} {
		if _, err := os.Stat(filepath.Join(id, f)); err != nil {
			t.Errorf("нет файла: %v", err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(id, "service"))
	if err != nil {
		t.Errorf("нет каталога service/: %v", err)
		return
	}
	if len(entries) == 0 {
		t.Error("каталог service/ пуст")
	}
	if _, err := os.Stat(filepath.Join(id, "service/go.mod")); err == nil {
		if _, err := os.Stat(filepath.Join(id, "service/vendor")); err != nil {
			t.Errorf("есть service/go.mod, но нет service/vendor: %v", err)
		}
	}
}

func checkTexts(t *testing.T, sc scenario.Scenario) {
	t.Helper()
	for name, v := range map[string]string{"Title": sc.Title, "Summary": sc.Summary, "Stack": sc.Stack, "Briefing": sc.Briefing, "Debrief": sc.Debrief} {
		if strings.TrimSpace(v) == "" {
			t.Errorf("пусто поле %s", name)
		}
	}
	if len(sc.FixHow) == 0 {
		t.Error("нет FixHow")
	}
	if len(sc.Hints) == 0 {
		t.Error("нет подсказок")
	}
	for i, h := range sc.Hints {
		if h.Title == "" || h.Text == "" {
			t.Errorf("подсказка %d пуста", i+1)
		}
	}
}

var debriefSections = [][]string{
	{"## Что случилось"},
	{"## Что сломано в коде", "## Что сломано в конфигурации"},
	{"## Как это находится"},
	{"## Как чинить"},
	{"## Почему очевидные «починки» не работают"},
	{"## Правило на будущее"},
	{"## Подробнее"},
}

// checkDebrief держит обязательную структуру разбора полётов по docs/debrief-guide.md.
func checkDebrief(t *testing.T, sc scenario.Scenario) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(sc.Debrief), "\n")
	wantH1 := "# Разбор: «" + sc.Title + "»"
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != wantH1 {
		t.Errorf("заголовок разбора %q, ждали %q", lines[0], wantH1)
	}
	var got []string
	inFence := false
	detailsAfterMore := false
	seenMore := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			got = append(got, line)
			if line == "## Подробнее" {
				seenMore = true
			}
		}
		if seenMore && strings.Contains(line, "<details>") {
			detailsAfterMore = true
		}
	}
	if len(got) != len(debriefSections) {
		t.Errorf("разделы разбора %v, ждали %v", got, debriefSections)
		return
	}
	for i, allowed := range debriefSections {
		matched := false
		for _, want := range allowed {
			if got[i] == want {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("раздел %d разбора %q, ждали один из %v", i+1, got[i], allowed)
		}
	}
	if !detailsAfterMore {
		t.Error("в разделе «Подробнее» нет ни одного блока <details>")
	}
}

func checkLoad(t *testing.T, l scenario.LoadProfile) {
	t.Helper()
	if l.RatePerSec <= 0 || len(l.Requests) == 0 {
		t.Fatalf("нагрузка пуста: %+v", l)
	}
	checkRequests(t, l.Requests)
	// Пустой залп каркас молча пропустит, и сюжет останется без симптома.
	if b := l.Burst; b != nil {
		if b.Every <= 0 || b.Size <= 0 || len(b.Requests) == 0 {
			t.Fatalf("залп пуст: %+v", *b)
		}
		checkRequests(t, b.Requests)
	}
}

func checkRequests(t *testing.T, reqs []scenario.Request) {
	t.Helper()
	for i, r := range reqs {
		if r.Weight <= 0 || r.Method == "" || !strings.HasPrefix(r.Path, "/") {
			t.Errorf("запрос %d: %+v", i+1, r)
		}
		for k, v := range r.Headers {
			if err := scenario.ValidateHeader(k, v); err != nil {
				t.Errorf("запрос %d, заголовок %q: %v", i+1, k, err)
			}
		}
	}
}

func checkAlert(t *testing.T, a scenario.Alert, m *scenario.Metric) {
	t.Helper()
	if a.MinErrorRate <= 0 && a.MaxP95 <= 0 && a.MaxMetric <= 0 {
		t.Error("у алерта нет порога: инцидент никогда не начнётся")
	}
	if a.MaxMetric > 0 && m == nil {
		t.Error("порог метрики без Metric: замеров не будет, алерт не поднимется")
	}
	if m != nil {
		if !m.Kind.Valid() {
			t.Errorf("неизвестный вид метрики %q", m.Kind)
		}
		if m.Action == "" || m.Title == "" || m.Hint == "" || m.Alert == "" {
			t.Errorf("у Metric не заполнены обязательные поля: %+v", *m)
		}
		if (m.Kind == "" || m.Kind == scenario.MetricSeconds) && m.Unit != "" && m.Unit != "с" {
			t.Errorf("у MetricSeconds единица должна быть пустой или \"с\", получено %q", m.Unit)
		}
		if a.MaxMetric > m.Kind.Max() {
			t.Errorf("порог MaxMetric=%v превышает потолок каркаса %v для %q", a.MaxMetric, m.Kind.Max(), m.Kind)
		}
	}
	if a.Text == "" {
		t.Error("у алерта нет текста")
	}
}

func checkChecks(t *testing.T, sc scenario.Scenario) {
	t.Helper()
	if len(sc.Checks) == 0 {
		t.Error("нет проверок")
	}
	for i, c := range sc.Checks {
		if c.Name == "" || c.Run == nil {
			t.Errorf("проверка %d неполна", i+1)
		}
	}
}

// checkGoroutines держит защиту от падений сервера: recover в verifier.run действует
// только в своей горутине, поэтому проверки сценариев обязаны запускать дочерние
// горутины через scenario.Group, а не через голый оператор go или sync.WaitGroup.
func checkGoroutines(t *testing.T, id string) {
	t.Helper()
	entries, err := os.ReadDir(id)
	if err != nil {
		t.Fatalf("каталог сценария: %v", err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(id, name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("разбор %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.GoStmt:
				pos := fset.Position(x.Pos())
				t.Errorf("%s:%d: голый go в коде сценария — используй scenario.Group", pos.Filename, pos.Line)
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && id.Name == "sync" && x.Sel.Name == "WaitGroup" {
					pos := fset.Position(x.Pos())
					t.Errorf("%s:%d: sync.WaitGroup в коде сценария — используй scenario.Group", pos.Filename, pos.Line)
				}
			}
			return true
		})
	}
}

func checkRepairs(t *testing.T, sc scenario.Scenario) {
	t.Helper()
	good, bad, restart := 0, 0, false
	for _, r := range sc.Repairs {
		if len(r.Edits) == 0 && r.Shell == "" {
			t.Errorf("починка %q ничего не делает", r.Name)
		}
		// Эти имена у случаев e2e без починки и с эталонным путём, по ним отбирает smoke.
		if r.Name == "без починки" || r.Name == "эталонный путь" {
			t.Errorf("имя починки %q занято случаем e2e", r.Name)
		}
		checkEdits(t, sc.ID, r)
		if r.Pass {
			good++
			if r.FailAt != "" || r.Hint != "" {
				t.Errorf("верная починка %q описывает провал", r.Name)
			}
			continue
		}
		bad++
		restart = restart || len(r.Edits) == 0 && strings.Contains(r.Shell, "svc restart")
	}
	if good < 1 || bad < 3 || !restart {
		t.Errorf("нужна верная починка и три ложных, среди них рестарт: верных %d, ложных %d, рестарт %v", good, bad, restart)
	}
}

// checkEdits прикладывает правки к файлам сервиса: устаревшая правка видна сразу, а не через час e2e.
func checkEdits(t *testing.T, id string, r scenario.Repair) {
	t.Helper()
	files := map[string]string{}
	for _, e := range r.Edits {
		src, ok := files[e.File]
		if !ok {
			b, err := os.ReadFile(filepath.Join(id, "service", e.File))
			if err != nil {
				t.Errorf("починка %q: %v", r.Name, err)
				continue
			}
			src = string(b)
		}
		if !strings.Contains(src, e.From) {
			t.Errorf("починка %q: в %s нет %q", r.Name, e.File, e.From)
		}
		files[e.File] = strings.Replace(src, e.From, e.To, 1)
	}
}

// checkReference требует, чтобы команды пути стояли в подсказках: e2e запускает их на
// стенде, и команда из подсказки не устареет незаметно.
func checkReference(t *testing.T, sc scenario.Scenario) {
	t.Helper()
	if len(sc.Reference) == 0 {
		t.Error("нет эталонного пути")
	}
	all := ""
	for _, h := range sc.Hints {
		all += h.Text + "\n"
	}
	for _, s := range sc.Reference {
		if s.Title == "" || s.Expect == "" || !strings.Contains(all, s.Cmd) || s.Cmd == "" {
			t.Errorf("шаг %q неполон или его команды нет в подсказках: %+v", s.Title, s)
		}
	}
}
