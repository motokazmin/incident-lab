// Package scenario — контракт между каркасом и сценариями. Leaf: зависит только
// от стандартной библиотеки, импортируется обеими сторонами.
package scenario

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Header — пользовательский HTTP-заголовок запроса.
type Header struct {
	Name  string
	Value string
}

// ValidateHeader проверяет имя и значение пользовательского заголовка.
// Запрещает пустые имена, невалидные символы, переводы строк и служебные
// заголовки, которые конфликтуют с http.Transport или телом запроса.
func ValidateHeader(name, value string) error {
	if name == "" {
		return fmt.Errorf("пустое имя заголовка")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
		if !ok {
			return fmt.Errorf("недопустимый символ в имени заголовка %q", name)
		}
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "transfer-encoding":
		return fmt.Errorf("служебный заголовок %q запрещён", name)
	}
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("перевод строки в значении заголовка %q", name)
	}
	return nil
}

// Request — один вид запроса в нагрузке. {id} в Path, Body и значениях Headers
// заменяется на случайный элемент IDs, а {seq} — на уникальный номер запроса в прогоне.
type Request struct {
	Weight  int
	Method  string
	Path    string
	Body    string
	Headers map[string]string
	IDs     []int
	// Expected — статусы, которые считаются успехом кроме 2xx.
	Expected []int
}

// IDs возвращает id от from до to включительно, для Request.IDs.
func IDs(from, to int) []int {
	out := make([]int, 0, max(to-from+1, 0))
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// LoadProfile описывает нагрузку. Последовательность запросов полностью
// определяется сидом стенда.
type LoadProfile struct {
	RatePerSec int
	Requests   []Request
	Burst      *Burst // пусто — без залпов
}

// Burst — залп поверх фона: каждые Every одновременно уходят Size запросов из Requests,
// как после пуша, когда клиенты жмут кнопку разом. Каркас ограничивает Size и Every.
// Порог алерта по p95 залп не видит, сюжету с залпами нужен порог по доле ошибок.
type Burst struct {
	Every       time.Duration
	Size        int
	Requests    []Request
	SameRequest bool // true — все Size запросов залпа отправляют копию одного запроса (один {id} и {seq})
}

// Rise — смена нагрузки по расписанию: через After после старта стенда идёт Load, и
// больше тихой части нет, в том числе после проверки починки.
type Rise struct {
	After time.Duration
	Load  LoadProfile
}

// Stats — итог прогона нагрузки, измеренный снаружи песочницы.
type Stats struct {
	Sent   int
	OK     int
	Failed int
	P95    time.Duration
}

// ErrorRate возвращает долю неуспешных запросов.
func (s Stats) ErrorRate() float64 {
	if s.Sent == 0 {
		return 1
	}
	return float64(s.Failed) / float64(s.Sent)
}

// Env — всё, что каркас разрешает проверке. Лимиты и жизненный цикл за ним.
type Env interface {
	// Do шлёт один запрос в учебный сервис с необязательными HTTP-заголовками.
	Do(ctx context.Context, method, path, body string, headers ...Header) (status int, resp []byte, err error)
	// RunLoad гонит нагрузку заданное время и возвращает то, что увидел снаружи.
	RunLoad(ctx context.Context, p LoadProfile, d time.Duration) (Stats, error)
	// Action выполняет именованное действие сценария внутри песочницы.
	// Вывод приходит из песочницы и подделывается пользователем, см. ADR 0004.
	Action(ctx context.Context, name string) (string, error)
}

// Result — итог одной проверки.
type Result struct {
	Pass   bool
	Detail string
	Hint   string // что подсказать дежурному при провале, текст задаёт сценарий
}

// Hint — ступень лестницы подсказок: от того, куда смотреть, до готовой правки.
type Hint struct {
	Title string
	Text  string
}

// ParseHints читает лестницу подсказок из markdown: заголовок «## » открывает ступень.
func ParseHints(md string) []Hint {
	var out []Hint
	for _, part := range strings.Split("\n"+md, "\n## ")[1:] {
		title, text, _ := strings.Cut(part, "\n")
		out = append(out, Hint{Title: strings.TrimSpace(title), Text: strings.TrimSpace(text)})
	}
	return out
}

// Check — одна проверка починки.
type Check struct {
	Name string
	Run  func(ctx context.Context, env Env) Result
}

// Edit — замена в файле учебного сервиса, путь от /srv/app.
type Edit struct {
	File, From, To string
}

// Repair — попытка починки, которую e2e выполняет на настоящем стенде. Ложные починки
// доказывают, что проверку нельзя пройти, не устранив причину.
type Repair struct {
	Name   string
	Edits  []Edit
	Shell  string // команда в терминале после правок
	Pass   bool   // должна ли починка пройти проверку
	FailAt string // часть названия или детали проверки, на которой провал; пусто — любая
	Hint   string // часть подсказки при провале; пусто — подсказки нет
	// AfterAlert — e2e чинит после алерта, под поднятой нагрузкой, как дежурный: медленное
	// верное решение не должно проваливаться от хвостов нагрузки.
	AfterAlert bool
}

// Step — шаг эталонного пути: команда из подсказки и то, что она должна показать на
// стенде со сбоем. После шагов e2e применяет первую верную починку.
type Step struct {
	Title  string
	Cmd    string
	Expect string
}

// Alert говорит, когда начинается инцидент. Решает каркас по тому, что нагрузка
// измерила снаружи: хватает любого из порогов, нулевой порог не отслеживается.
type Alert struct {
	MinErrorRate float64       // доля ошибок за окно наблюдения
	MaxP95       time.Duration // типичное за окно время ответа
	MaxMetric    float64       // порог >= по нижней медиане метрики, нужен Scenario.Metric
	Text         string        // что объяснить дежурному, когда сбой начался
}

// MetricKind задаёт тип и верхний предел приёма метрики действием сюжета (ADR 0016).
// Потолки принадлежат каркасу: сценарий не может их ослабить.
type MetricKind string

const (
	MetricSeconds MetricKind = "seconds" // пусто — то же самое, потолок [0, 86400], единица "с"
	MetricCount   MetricKind = "count"   // потолок [0, 99999], единица необязательна
)

// Valid проверяет, что вид метрики известен каркасу.
func (k MetricKind) Valid() bool {
	return k == "" || k == MetricSeconds || k == MetricCount
}

// Max возвращает верхний предел значения, которое каркас примет из песочницы.
func (k MetricKind) Max() float64 {
	switch k {
	case "", MetricSeconds:
		return 86400
	case MetricCount:
		return 99999
	default:
		return 0
	}
}

// EffectiveUnit возвращает единицу измерения для графика и алерта.
// Для MetricSeconds единица всегда "с", чтобы сценарий не расходился с потолком.
func (k MetricKind) EffectiveUnit(unit string) string {
	if k == "" || k == MetricSeconds {
		return "с"
	}
	return unit
}

// Metric — прикладная метрика, которой не видно в статусах и задержке HTTP (например,
// возраст самого старого заказа без письма или число повторных списаний за окно). Каркас
// вызывает Action, пока идёт нагрузка, и рисует отдельный график. Действие печатает одно
// конечное неотрицательное число. Вывод из песочницы, поэтому годится для алерта и графика,
// а не для вердикта проверки, см. ADR 0004 и ADR 0016.
type Metric struct {
	Action string     // имя действия в госте
	Kind   MetricKind // пусто — MetricSeconds
	Title  string     // заголовок графика глазами дежурного
	Hint   string     // пояснение под заголовком графика
	Unit   string     // для MetricCount (например, "шт"); для MetricSeconds всегда "с"
	Alert  string     // префикс строки алерта без числа: "АЛЕРТ: <Alert> <N> [<Unit>]"
}

// Fault — управляемый сбой зависимости по расписанию (см. ADR 0015). Каркас вызывает
// Action в госте, пока идёт нагрузка: при первом запуске — через After от старта, после
// проверки починки — сразу. Если Every > 0, повторяет вызов с периодом не меньше лимита каркаса.
type Fault struct {
	After  time.Duration
	Every  time.Duration // 0 — один раз за фазу нагрузки
	Action string
}

// Tier — класс ресурсов песочницы. Конкретные vCPU, память и диск задаёт каркас
// (см. ADR 0014): сценарий выбирает только профиль и не может ослабить лимиты.
type Tier string

const (
	TierSmall    Tier = "small"
	TierStandard Tier = "standard"
	TierLarge    Tier = "large"
)

// Scenario — декларация инцидента. Сценарий не знает, как устроена песочница.
// ID равен имени папки и образа, см. ADR 0005.
type Scenario struct {
	ID        string
	Tier      Tier   // пусто — TierStandard
	Title     string // симптом глазами дежурного: диагноз название не выдаёт
	Summary   string // что случилось и что нужно сделать, для списка задач
	Stack     string // чем придётся пользоваться и сколько это займёт
	Briefing  string
	Debrief   string
	Hints     []Hint   // открываются строго по порядку
	FixHow    []string // как применить правку, по шагу на строку
	Alert     Alert
	Load      LoadProfile
	Rise      *Rise   // пусто — нагрузка не меняется
	Metric    *Metric // пусто — прикладная метрика не отслеживается
	Fault     *Fault  // пусто — сбой по расписанию не вызывается
	Checks    []Check
	Repairs   []Repair // только для тестов, дежурному не показывается
	Reference []Step   // путь от симптома к причине; закрывается как и Repairs
}
