package silence

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGrafanaPrefixTokenAndCreate(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("User-Agent"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/grafana/api/alertmanager/grafana/api/v2/silences":
			var s Silence
			if err := json.NewDecoder(r.Body).Decode(&s); err != nil || s.Status != nil || len(s.Matchers) != 2 {
				http.Error(w, "bad", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"silenceID": "s1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	api := ForGrafana(srv.URL+"/grafana/", "glsa_x")
	api.UserAgent = "anypush-alertmanager/test"
	in := Silence{Matchers: Equal(map[string]string{"b": "2", "a": "1", "empty": ""}), StartsAt: time.Now(),
		EndsAt: time.Now().Add(15 * time.Minute), CreatedBy: "Sam via anypush", Comment: "ACK"}
	in.Status = &struct {
		State string `json:"state"`
	}{"active"}
	id, err := api.Create(context.Background(), in)
	if err != nil || id != "s1" {
		t.Fatal(id, err)
	}
	if seen[0] != "POST /grafana/api/alertmanager/grafana/api/v2/silences Bearer glsa_x anypush-alertmanager/test" {
		t.Fatal(seen)
	}
}

func TestExpireOfAGoneSilenceIsFine(t *testing.T) {
	code, body := 404, "not found"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v2/silence/s%2F1" && r.URL.RawPath != "/api/v2/silence/s%2F1" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		http.Error(w, body, code)
	}))
	defer srv.Close()
	api := ForAlertmanager(srv.URL)
	if err := api.Expire(context.Background(), "s/1"); err != nil {
		t.Fatal(err)
	}
	code, body = 500, "silence s/1 already expired"
	if err := api.Expire(context.Background(), "s/1"); err != nil {
		t.Fatal(err)
	}
	code, body = 403, "forbidden"
	err := api.Expire(context.Background(), "s/1")
	if se, ok := err.(*StatusError); !ok || se.Status != 403 {
		t.Fatal(err)
	}
}

func TestAlertsFilterQuotesValues(t *testing.T) {
	var q map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query()
		_, _ = w.Write([]byte(`[{"fingerprint":"f1","labels":{"a":"x"},"status":{"state":"suppressed","silencedBy":["s1"]}}]`))
	}))
	defer srv.Close()
	api := ForAlertmanager(srv.URL)
	api.User, api.Pass = "u", "p"
	out, err := api.Alerts(context.Background(), Equal(map[string]string{"job": `api "eu"`, "path": `c:\x`}))
	if err != nil || len(out) != 1 || out[0].Status.SilencedBy[0] != "s1" {
		t.Fatal(out, err)
	}
	f := q["filter"]
	if len(f) != 2 || f[0] != `job="api \"eu\""` || f[1] != `path="c:\\x"` || q["silenced"][0] != "true" ||
		q["inhibited"][0] != "true" || q["active"][0] != "true" {
		t.Fatal(q)
	}
}

func TestFormat(t *testing.T) {
	for m, want := range map[Matcher]string{
		{Name: "a", Value: "1", IsEqual: true}:                  `a="1"`,
		{Name: "a", Value: "1"}:                                 `a!="1"`,
		{Name: "a", Value: "1.*", IsRegex: true, IsEqual: true}: `a=~"1.*"`,
		{Name: "a", Value: "1.*", IsRegex: true}:                `a!~"1.*"`,
		{Name: "a", Value: "x\ny", IsEqual: true}:               `a="x\ny"`,
	} {
		if got := Format(m); got != want {
			t.Errorf("%+v: %s want %s", m, got, want)
		}
	}
}
