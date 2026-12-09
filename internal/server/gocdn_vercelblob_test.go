package server

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wpgo/internal/gocdn/blobfake"
)

// gocdnBlobSite is a site with Pursae CDN on and the Vercel Blob client pointed at a fake store.
func gocdnBlobSite(t *testing.T, public bool) (*gocdnTestSite, *blobfake.Server) {
	t.Helper()
	s := gocdnSite(t)
	f := blobfake.New("teststore", public)
	t.Cleanup(f.Close)
	gocdnBlobAPI, gocdnBlobContent = f.API(), f.ContentBase()
	t.Cleanup(func() { gocdnBlobAPI, gocdnBlobContent = "", "" })
	return s, f
}

// configureBlob saves the Storage screen as the Vercel Blob form posts it (no S3 fields).
func (s *gocdnTestSite) configureBlob(extra url.Values) (int, string) {
	s.t.Helper()
	_, body, _ := get(s.t, s.c, s.ts.URL+"/wp-admin/gocdn")
	form := url.Values{"_wpnonce": {formNonce(s.t, body)}, "do": {"save"}, "provider": {"vercel-blob"},
		"object-prefix": {"wp-content/uploads/"}, "local-delivery": {"redirect"}, "public-read": {"1"}}
	for k, v := range extra {
		form[k] = v
	}
	code, _, loc := post(s.t, s.c, s.ts.URL+"/wp-admin/gocdn", form)
	return code, loc
}

func TestGoCDNVercelBlobOffloadServeDelete(t *testing.T) {
	s, f := gocdnBlobSite(t, true)
	if code, loc := s.configureBlob(url.Values{"secret-access-key": {f.Token}}); code != http.StatusFound || !strings.Contains(loc, "gocdn-msg") {
		t.Fatalf("save: %d %s", code, loc)
	}
	st := s.srv.gocdnLoad()
	if st.Bucket != "teststore" || st.Endpoint != "" || !strings.HasPrefix(st.SecretKey, gocdnSealPrefix) {
		t.Fatalf("stored settings: bucket %q endpoint %q sealed %v", st.Bucket, st.Endpoint, strings.HasPrefix(st.SecretKey, gocdnSealPrefix))
	}
	_, page, _ := get(t, s.c, s.ts.URL+"/wp-admin/gocdn")
	if strings.Contains(page, f.Token) || !strings.Contains(page, "Read-write token") || strings.Contains(page, `name="sse-type"`) || strings.Contains(page, `name="endpoint"`) {
		t.Fatal("the Vercel Blob form shows the token or S3 fields")
	}

	// The connection test passes and leaves nothing behind.
	_, out, _ := post(t, s.c, s.ts.URL+"/wp-admin/gocdn", url.Values{"_wpnonce": {formNonce(t, page)}, "do": {"test"}})
	if !strings.Contains(out, "Connection test passed") || !strings.Contains(out, "Public delivery URL: OK") {
		t.Fatalf("test connection: %s", between(out, "gc-steps", "</ol>"))
	}
	if keys := f.Keys(); len(keys) != 0 {
		t.Fatalf("probe left behind: %v", keys)
	}

	att := s.upload("Blob Photo.jpg", gocdnTestImage(1200, 800, "jpeg"))
	id := int64(att["id"].(float64))
	src := att["source_url"].(string)
	rel := src[strings.Index(src, "/wp-content/uploads/")+len("/wp-content/uploads/"):]
	a, err := s.srv.store.GetAttachment(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	files := gocdnAttachmentFiles(a)
	for _, file := range files {
		o := f.Object("wp-content/uploads/" + file)
		if o == nil {
			t.Fatalf("%s not in the store (have %v)", file, f.Keys())
		}
		if o.ContentType != "image/jpeg" || o.MaxAge != 31536000 {
			t.Errorf("%s stored as %q max-age %d", file, o.ContentType, o.MaxAge)
		}
	}
	public := f.ContentBase() + "/wp-content/uploads/" + rel
	_, view, _ := s.restJSON(http.MethodGet, "/wp-json/wp/v2/media/"+itoa64(id), nil)
	if view["source_url"] != public {
		t.Errorf("REST source_url %v, want %s", view["source_url"], public)
	}

	// Removed from the server: redirect to the blob, or proxied.
	if code, _, _ := s.pageForm("offload", url.Values{"copy-to-s3": {"1"}, "remove-local-file": {"1"}, "serve-from-s3": {"1"}}); code != http.StatusFound {
		t.Fatal("save offload settings")
	}
	s.srv.gocdnRemoveLocal(context.Background(), id)
	if _, err := os.Stat(filepath.Join(s.srv.cfg.UploadsDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
		t.Fatalf("local copy not removed: %v", err)
	}
	resp := doGet(t, gocdnAnon(), s.ts.URL+"/wp-content/uploads/"+rel, nil)
	readAll(resp)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != public {
		t.Fatalf("removed file: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// "signed" has no Vercel Blob equivalent: saved as the proxy.
	s.configureBlob(url.Values{"local-delivery": {"signed"}})
	if st := s.srv.gocdnLoad(); st.LocalDelivery != "proxy" || st.Bucket != "teststore" {
		t.Fatalf("after a save without the token: delivery %q bucket %q", st.LocalDelivery, st.Bucket)
	}
	resp = doGet(t, gocdnAnon(), s.ts.URL+"/wp-content/uploads/"+rel, nil)
	body := readAll(resp)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, f.Object("wp-content/uploads/"+rel).Body) {
		t.Fatalf("proxied: %d", resp.StatusCode)
	}
	// The image editor brings the file back.
	if err := s.srv.gocdnEnsureLocal(context.Background(), rel); err != nil {
		t.Fatal(err)
	}

	if code, _, raw := s.restJSON(http.MethodDelete, "/wp-json/wp/v2/media/"+itoa64(id)+"?force=true", nil); code != http.StatusOK {
		t.Fatalf("delete: %d %.200s", code, raw)
	}
	if keys := f.Keys(); len(keys) != 0 {
		t.Errorf("blobs left after the attachment was deleted: %v", keys)
	}
	if len(f.Errors) != 0 {
		t.Fatalf("protocol problems: %v", f.Errors)
	}
}

// A private store: files go up with the token, media URLs stay on the site and are proxied.
func TestGoCDNVercelBlobPrivateStore(t *testing.T) {
	s, f := gocdnBlobSite(t, false)
	if code, loc := s.configureBlob(url.Values{"secret-access-key": {f.Token}, "public-read": nil, "delivery-domain": {"https://media.cdn.test"}}); code != http.StatusFound || !strings.Contains(loc, "gocdn-msg") {
		t.Fatalf("save: %d %s", code, loc)
	}
	if b := gocdnPublicBase(s.srv.gocdnLoad()); b != "" {
		t.Fatalf("a private store has no public base, got %q", b)
	}
	att := s.upload("Private Store.jpg", gocdnTestImage(400, 300, "jpeg"))
	id := int64(att["id"].(float64))
	src := att["source_url"].(string)
	rel := src[strings.Index(src, "/wp-content/uploads/")+len("/wp-content/uploads/"):]
	if f.Object("wp-content/uploads/"+rel) == nil {
		t.Fatalf("not uploaded: %v", f.Keys())
	}
	_, view, _ := s.restJSON(http.MethodGet, "/wp-json/wp/v2/media/"+itoa64(id), nil)
	if v, _ := view["source_url"].(string); !strings.HasPrefix(v, s.ts.URL) {
		t.Errorf("a private store's URL was rewritten: %v", v)
	}
	s.pageForm("offload", url.Values{"copy-to-s3": {"1"}, "remove-local-file": {"1"}, "serve-from-s3": {"1"}})
	s.srv.gocdnRemoveLocal(context.Background(), id)
	resp := doGet(t, gocdnAnon(), s.ts.URL+"/wp-content/uploads/"+rel, nil)
	body := readAll(resp)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, f.Object("wp-content/uploads/"+rel).Body) {
		t.Fatalf("a removed file of a private store is proxied: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// BLOB_READ_WRITE_TOKEN is used while no token is saved, and is never written to the database;
// switching from S3 drops the S3 secret, which is no Vercel Blob token.
func TestGoCDNVercelBlobEnvToken(t *testing.T) {
	s, f := gocdnBlobSite(t, true)
	s.configure(nil) // an S3 connection with a saved secret first
	t.Setenv(gocdnBlobTokenEnv, f.Token)
	if code, loc := s.configureBlob(nil); code != http.StatusFound || !strings.Contains(loc, "gocdn-msg") {
		t.Fatalf("save: %d %s", code, loc)
	}
	st := s.srv.gocdnLoad()
	if st.SecretKey != "" || st.Bucket != "teststore" || !s.srv.gocdnConfigured(st) {
		t.Fatalf("env token: secret saved %v bucket %q configured %v", st.SecretKey != "", st.Bucket, s.srv.gocdnConfigured(st))
	}
	raw := s.srv.settings.Get(gocdnOption).(map[string]any)
	if v, _ := raw["secret-access-key"].(string); v != "" {
		t.Fatal("a secret is stored although the token comes from the environment")
	}
	s.upload("Env Token.jpg", gocdnTestImage(200, 200, "jpeg"))
	if len(f.Keys()) == 0 {
		t.Fatal("nothing uploaded with the environment's token")
	}
	_, page, _ := get(t, s.c, s.ts.URL+"/wp-admin/gocdn")
	if !strings.Contains(page, "set in BLOB_READ_WRITE_TOKEN") || strings.Contains(page, f.Token) {
		t.Fatal("the form does not say the token comes from the environment, or shows it")
	}
	// A token of the wrong shape is refused with advice.
	if code, loc := s.configureBlob(url.Values{"secret-access-key": {"not-a-token"}}); code != http.StatusFound || !strings.Contains(loc, "gocdn-error") {
		t.Fatalf("bad token accepted: %d %s", code, loc)
	}
}
