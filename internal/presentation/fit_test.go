package presentation

import "testing"

func TestFit(t *testing.T) {
	s, err := Parse([]byte(`{"presentations":[{"id":"p","name":"P","fit":"fill","slides":[
		{"type":"web","url":"https://a.example/"},
		{"type":"web","url":"https://b.example/","fit":"stretch"},
		{"type":"web","url":"https://c.example/","fit":"sideways"}]},
		{"id":"q","name":"Q","fit":"nonsense","slides":[{"type":"web","url":"https://d.example/"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := New(Options{})
	want := map[string][]string{"p": {FitFill, FitStretch, FitFill}, "q": {FitFit}}
	for _, pr := range s.Presentations {
		items := p.readyLocked(&pr)
		for i, it := range items {
			if it.Fit != want[pr.ID][i] {
				t.Errorf("%s slide %d: fit %q, want %q", pr.ID, i+1, it.Fit, want[pr.ID][i])
			}
		}
	}
}
