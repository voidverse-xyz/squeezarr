package httpapi

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"squeezarr/v2/internal/store"
)

func TestStreamRequiresSessionAndStopsOnRevocation(t *testing.T) {
	password := store.ID()
	c, db := api(t, password)
	c.call("GET", "events", nil, 401)
	var login session
	payload := c.call("POST", "auth/login", map[string]string{"password": password}, 200)
	if err := json.Unmarshal(payload, &login); err != nil {
		t.Fatal(err)
	}
	c.token = login.Token
	server := httptest.NewServer(c.handler)
	defer server.Close()
	client := server.Client()
	client.Timeout = 6 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v2/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+login.Token)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("not an event stream")
	}
	reader := bufio.NewReader(res.Body)
	expect := func(n uint64) {
		t.Helper()
		for _, want := range []string{"event: refresh\n", fmt.Sprintf("data: %d\n", n), "\n"} {
			got, err := reader.ReadString('\n')
			if err != nil || got != want {
				t.Fatal(got, err)
			}
		}
	}
	expect(db.Sequence())
	for range 5 {
		if err := db.Record(t.Context(), "info", "change", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	expect(db.Sequence())
	c.call("POST", "auth/logout", struct{}{}, 200)
	if err := db.Record(t.Context(), "info", "change", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("stream stayed open after revocation: %v", err)
	}
}
