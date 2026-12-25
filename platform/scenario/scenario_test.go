package scenario

import (
	"reflect"
	"testing"
)

func TestParseHints(t *testing.T) {
	md := "## Первая\n\nТекст.\n\n```\n# не заголовок\n```\n\n## Вторая\n\nЕщё.\n"
	want := []Hint{{Title: "Первая", Text: "Текст.\n\n```\n# не заголовок\n```"}, {Title: "Вторая", Text: "Ещё."}}
	if got := ParseHints(md); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if got := ParseHints("текст без заголовков\n"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestIDs(t *testing.T) {
	if got := IDs(3, 5); !reflect.DeepEqual(got, []int{3, 4, 5}) {
		t.Fatalf("%v", got)
	}
	if got := IDs(7, 7); !reflect.DeepEqual(got, []int{7}) {
		t.Fatalf("%v", got)
	}
	if got := IDs(5, 3); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

func TestMetricKind(t *testing.T) {
	if !MetricKind("").Valid() || !MetricSeconds.Valid() || !MetricCount.Valid() {
		t.Fatal("ожидались валидные виды метрик")
	}
	if MetricKind("percent").Valid() || MetricKind("unknown").Valid() {
		t.Fatal("неизвестный вид метрики принят")
	}
	if MetricSeconds.Max() != 86400 || MetricKind("").Max() != 86400 || MetricCount.Max() != 99999 || MetricKind("bad").Max() != 0 {
		t.Fatalf("потолки: sec=%v empty=%v count=%v bad=%v", MetricSeconds.Max(), MetricKind("").Max(), MetricCount.Max(), MetricKind("bad").Max())
	}
	if MetricSeconds.EffectiveUnit("мс") != "с" || MetricCount.EffectiveUnit("шт") != "шт" || MetricCount.EffectiveUnit("") != "" {
		t.Fatal("неверная EffectiveUnit")
	}
}

func TestValidateHeader(t *testing.T) {
	for _, ok := range []Header{
		{Name: "Idempotency-Key", Value: "pay-1"},
		{Name: "X-Forwarded-For", Value: "10.0.0.1"},
		{Name: "Content-Type", Value: "application/json"},
	} {
		if err := ValidateHeader(ok.Name, ok.Value); err != nil {
			t.Errorf("заголовок %+v отклонён: %v", ok, err)
		}
	}
	for _, bad := range []Header{
		{Name: "", Value: "x"},
		{Name: "Bad Name", Value: "x"},
		{Name: "Bad:Name", Value: "x"},
		{Name: "Host", Value: "evil.com"},
		{Name: "host", Value: "evil.com"},
		{Name: "Content-Length", Value: "5"},
		{Name: "Transfer-Encoding", Value: "chunked"},
		{Name: "Idempotency-Key", Value: "a\r\nX-Inject: 1"},
		{Name: "Idempotency-Key", Value: "a\nb"},
	} {
		if err := ValidateHeader(bad.Name, bad.Value); err == nil {
			t.Errorf("невалидный заголовок %+v принят", bad)
		}
	}
}
