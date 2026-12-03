package metrics

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

func currentSeries(t *testing.T, m *Metrics) string {
	t.Helper()
	families, err := m.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != "exitswitch_current_location" {
			continue
		}
		for _, s := range f.GetMetric() {
			out = append(out, fmt.Sprintf("%s=%g", s.GetLabel()[0].GetValue(), s.GetGauge().GetValue()))
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestSetCurrentLocation(t *testing.T) {
	m := New()
	steps := []struct {
		ids     []string
		current string
		want    string
	}{
		{[]string{"nl", "jp"}, "", "jp=0 nl=0"},
		{[]string{"nl", "jp"}, "jp", "jp=1 nl=0"},
		{[]string{"nl", "se"}, "jp", "jp=1 nl=0 se=0"}, // current kept after a reload removed it
		{[]string{"nl", "se"}, "se", "nl=0 se=1"},      // stale jp series deleted
	}
	for i, s := range steps {
		m.SetCurrentLocation(s.ids, s.current)
		if got := currentSeries(t, m); got != s.want {
			t.Errorf("step %d: series = %q, want %q", i, got, s.want)
		}
	}
}
