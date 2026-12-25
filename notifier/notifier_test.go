package notifier

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeChat(t *testing.T, status int, answer string) (address string, last func() (map[string]any, string)) {
	var body map[string]any
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		query = r.URL.RawQuery
		w.WriteHeader(status)
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() (map[string]any, string) { return body, query }
}

func TestSlackEscapes(t *testing.T) {
	address, last := fakeChat(t, 200, "ok")
	err := Slack{address}.Notify(context.Background(), Message{Title: "shop", Lines: []string{"error: a && b <!channel>"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := last()
	if want := "*shop*\nerror: a &amp;&amp; b &lt;!channel&gt;"; body["text"] != want {
		t.Errorf("got %q", body["text"])
	}
}

func TestDingTalk(t *testing.T) {
	address, last := fakeChat(t, 200, `{"errcode":0,"errmsg":"ok"}`)
	robot := DingTalk{address + "/robot/send?access_token=T0KEN", "SECabc"}
	if err := robot.Notify(context.Background(), Message{Title: "shop"}); err != nil {
		t.Fatal(err)
	}
	if _, q := last(); !strings.Contains(q, "access_token=T0KEN") || !strings.Contains(q, "sign=") || !strings.Contains(q, "timestamp=") {
		t.Errorf("query %q", q)
	}

	address, _ = fakeChat(t, 200, `{"errcode":310000,"errmsg":"sign not match"}`)
	err := DingTalk{Webhook: address}.Notify(context.Background(), Message{})
	if err == nil || !strings.Contains(err.Error(), "310000: sign not match") {
		t.Errorf("a refusal with status 200 must be an error, got %v", err)
	}
	address, _ = fakeChat(t, 200, "<html>login</html>")
	if err := (DingTalk{Webhook: address}).Notify(context.Background(), Message{}); err == nil {
		t.Error("an answer that is not from DingTalk must be an error")
	}
}

// Computed with: printf '%s\n%s' 1700000000000 SECabc | openssl dgst -sha256 -hmac SECabc -binary | base64
func TestSign(t *testing.T) {
	if got := sign("1700000000000", "SECabc"); got != "jcUpW0QmtKduN03n4JqQ0PBosVjqnM8gU7fIIvsDmCM=" {
		t.Errorf("got %s", got)
	}
}

func TestErrorsDoNotShowTheAddress(t *testing.T) {
	down := httptest.NewServer(nil)
	down.Close()
	for _, address := range []string{down.URL + "/T0KEN", "http://bad host/T0KEN", "://T0KEN", "T0KEN\n"} {
		for _, n := range []Notifier{Slack{address}, DingTalk{address, ""}, DingTalk{address, "s"}} {
			if err := n.Notify(context.Background(), Message{}); err == nil || strings.Contains(err.Error(), "T0KEN") {
				t.Errorf("%T %q: %v", n, address, err)
			}
		}
	}
}
