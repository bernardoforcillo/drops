package cfqueue_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bernardoforcillo/drops/cloudflare"
	"github.com/bernardoforcillo/drops/cloudflare/queues"
	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/events/cfqueue"
)

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	ch := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Body json.RawMessage `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
		}
		ch <- string(v.Body)
		fmt.Fprint(w, `{"success":true,"errors":[],"result":{}}`)
	}))
	defer srv.Close()
	client, err := cloudflare.New("acct", cloudflare.WithAPIToken("fixture"), cloudflare.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	publisher := cfqueue.Publisher{Queue: queues.New(client).Queue("queue")}
	m, err := events.Topic[int]("count").Publish(ctx, publisher, 5)
	if err != nil {
		t.Fatal(err)
	}
	retry := errors.New("retry")
	handler := cfqueue.Forward(events.PublishFunc(func(_ context.Context, msg events.Message) error {
		if msg.ID != m.ID || msg.Topic != "count" || string(msg.Data) != "5" {
			t.Fatal(msg)
		}
		return retry
	}))
	if err = handler(ctx, queues.PulledMessage{Body: <-ch}); !errors.Is(err, retry) {
		t.Fatal(err)
	}
}
