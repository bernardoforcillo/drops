package r2store_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bernardoforcillo/drops/cloudflare"
	"github.com/bernardoforcillo/drops/cloudflare/r2"
	"github.com/bernardoforcillo/drops/storage/r2store"
	"github.com/bernardoforcillo/drops/storage/storagetest"
)

func TestR2(t *testing.T) {
	var mu sync.Mutex
	var body []byte
	var typ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/accounts/acct/r2/buckets/docs/objects/reports/a b.txt" {
			t.Errorf("path %q", r.URL.Path)
		}
		if typ == "" && r.Method != "PUT" {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":10006,"message":"object not found"}]}`)
			return
		}
		switch r.Method {
		case "PUT":
			body, _ = io.ReadAll(r.Body)
			typ = r.Header.Get("Content-Type")
		case "GET":
			w.Header().Set("Content-Type", typ)
			if _, err := w.Write(body); err != nil {
				t.Error(err)
			}
			return
		case "DELETE":
			typ = ""
		default:
			t.Errorf("method %s", r.Method)
		}
		fmt.Fprint(w, `{"success":true,"errors":[],"result":{}}`)
	}))
	defer srv.Close()
	client, err := cloudflare.New("acct", cloudflare.WithAPIToken("fixture"), cloudflare.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	storagetest.Check(t, r2store.Store{Bucket: r2.New(client).Bucket("docs")})
}
