package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSend(t *testing.T) {
	got := map[string]map[string]any{}
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &m)
		got[r.URL.Path] = m
		w.WriteHeader(status)
		io.WriteString(w, "no such thing: "+r.URL.Path)
	}))
	defer srv.Close()
	n := &Notifier{TelegramToken: "SECRET", TelegramChat: "42", Webhook: srv.URL + "/hook/SECRET", telegramAPI: srv.URL}
	m := Message{Server: "prod", Host: "h", Status: "problem", Text: "ş" + strings.Repeat("x", 5000)}
	if err := n.Send(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	tg := got["/botSECRET/sendMessage"]
	if tg["chat_id"] != "42" || len(tg["text"].(string)) > 4000 || !strings.HasPrefix(tg["text"].(string), "ş") {
		t.Errorf("Telegram got %v", tg)
	}
	if h := got["/hook/SECRET"]; h["server"] != "prod" || h["status"] != "problem" || len(h["text"].(string)) < 5000 {
		t.Errorf("the webhook got %v", h)
	}
	if err := Ping(t.Context(), srv.URL+"/ping"); err != nil {
		t.Error(err)
	}
	// Errors must not reveal the secrets in the addresses.
	status = http.StatusForbidden
	err := n.Send(t.Context(), m)
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "403: no such thing") {
		t.Errorf("got %v", err)
	}
	srv.Close()
	if again, err := do(func() (*http.Request, error) { return http.NewRequest("GET", srv.URL+"/SECRET", nil) }, true); !again || err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("got %v %v", again, err)
	}
}
