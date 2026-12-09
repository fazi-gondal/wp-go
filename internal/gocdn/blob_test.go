package gocdn_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"wpgo/internal/gocdn"
	"wpgo/internal/gocdn/blobfake"
)

func blobClient(f *blobfake.Server) *gocdn.Client {
	return &gocdn.Client{Kind: gocdn.KindVercelBlob, Endpoint: f.API(), BlobContentBase: f.ContentBase(),
		Bucket: gocdn.BlobStoreID(f.Token), SecretKey: f.Token, BlobPublic: f.Public}
}

func TestBlobStoreID(t *testing.T) {
	for tok, want := range map[string]string{
		"vercel_blob_rw_AbC123xyz_SecretPart":   "abc123xyz",
		"vercel_blob_rw_store_secret_with_more": "store",
		"vercel_blob_rw__secret":                "",
		"vercel_blob_rw_st.re_secret":           "",
		"vercel_blob_rw_store":                  "",
		"aws_blob_rw_store_secret":              "",
		"":                                      "",
	} {
		if got := gocdn.BlobStoreID(tok); got != want {
			t.Errorf("BlobStoreID(%q) = %q, want %q", tok, got, want)
		}
	}
	if got := gocdn.BlobPublicBase("abc", true); got != "https://abc.public.blob.vercel-storage.com" {
		t.Errorf("public base %q", got)
	}
}

func TestBlobClientRoundTrip(t *testing.T) {
	f := blobfake.New("teststore", true)
	defer f.Close()
	cl := blobClient(f)
	ctx := context.Background()
	key := "wp-content/uploads/2026/12/a photo+1.jpg"
	body := []byte("0123456789abcdefghij")
	if err := cl.Put(ctx, key, body, gocdn.PutOptions{ContentType: "image/jpeg", CacheControl: "public, max-age=31536000, immutable", ACL: "public-read"}); err != nil {
		t.Fatal(err)
	}
	o := f.Object(key)
	if o == nil || !bytes.Equal(o.Body, body) || o.ContentType != "image/jpeg" || o.MaxAge != 31536000 {
		t.Fatalf("stored %+v", o)
	}
	// Written again under the same pathname (overwrite allowed, no random suffix).
	if err := cl.Put(ctx, key, body, gocdn.PutOptions{CacheControl: "private, no-store"}); err != nil {
		t.Fatal(err)
	}
	if o := f.Object(key); o.MaxAge != 60 {
		t.Errorf("no-store max age %d, want Vercel's minimum 60", o.MaxAge)
	}
	h, err := cl.Head(ctx, key)
	if err != nil || h.Size != int64(len(body)) || h.Key != key || h.LastModified.IsZero() {
		t.Fatalf("head %+v %v", h, err)
	}
	rc, _, err := cl.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, body) {
		t.Fatalf("get %q", got)
	}
	part, err := cl.GetRange(ctx, key, 5, 9)
	if err != nil || string(part) != "56789" {
		t.Fatalf("range %q %v", part, err)
	}
	p, err := cl.GetRanged(ctx, key, "bytes=10-")
	if err != nil || p.Status != 206 {
		t.Fatalf("ranged %v %v", p, err)
	}
	p.Body.Close()

	if err := cl.Copy(ctx, cl.Bucket, key, "wp-content/uploads/copy.jpg", gocdn.PutOptions{ContentType: "image/jpeg"}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Copy(ctx, "otherstore", key, "x.jpg", gocdn.PutOptions{}); err == nil {
		t.Error("a copy from another store should fail (callers then stream)")
	}
	if _, err := cl.PresignGet(key, 3600); err == nil {
		t.Error("Vercel Blob has no presigned URLs")
	}

	// Listing: flat with paging, and folded into folders.
	f.Put("wp-content/uploads/2026/11/b.jpg", []byte("b"), "image/jpeg")
	f.Put("wp-content/uploads/z.txt", []byte("z"), "text/plain")
	var all []string
	token := ""
	for pages := 0; ; pages++ {
		res, err := cl.List(ctx, "wp-content/uploads/", "", token, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range res.Objects {
			all = append(all, o.Key)
		}
		if !res.Truncated {
			break
		}
		token = res.NextToken
		if pages > 5 {
			t.Fatal("paging does not end")
		}
	}
	if len(all) != 4 {
		t.Fatalf("listed %v", all)
	}
	res, err := cl.List(ctx, "wp-content/uploads/", "/", "", 100)
	if err != nil || len(res.Objects) != 2 || len(res.Prefixes) != 1 || res.Prefixes[0] != "wp-content/uploads/2026/" {
		t.Fatalf("folded %+v %v", res, err)
	}
	if _, err := cl.List(ctx, "", "|", "", 1); err == nil {
		t.Error("a delimiter other than / should be refused")
	}

	if err := cl.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(ctx, key); err != nil {
		t.Fatalf("deleting a missing blob: %v", err)
	}
	if _, err := cl.Head(ctx, key); !gocdn.IsNotFound(err) {
		t.Fatalf("head after delete: %v", err)
	}
	if _, _, err := cl.Get(ctx, key); !gocdn.IsNotFound(err) {
		t.Fatalf("get after delete: %v", err)
	}
	for _, bad := range []string{"", "dir/", "a//b", strings.Repeat("x", 951), "a\nb"} {
		if err := cl.Put(ctx, bad, body, gocdn.PutOptions{}); err == nil {
			t.Errorf("pathname %q accepted", bad)
		}
	}
	if len(f.Errors) != 0 {
		t.Fatalf("protocol problems: %v", f.Errors)
	}
}

func TestBlobMultipartUpload(t *testing.T) {
	f := blobfake.New("mpustore", true)
	defer f.Close()
	cl := blobClient(f)
	data := bytes.Repeat([]byte("0123456789"), (11<<20)/10+7) // 11 MB and a bit: 3 parts of 5 MB
	used, err := cl.Upload(context.Background(), "big/video.mp4", bytes.NewReader(data), int64(len(data)),
		gocdn.UploadOptions{PutOptions: gocdn.PutOptions{ContentType: "video/mp4"}, Threshold: 6 << 20, PartSize: 5 << 20})
	if err != nil || !used {
		t.Fatalf("multipart %v %v", used, err)
	}
	o := f.Object("big/video.mp4")
	if o == nil || !bytes.Equal(o.Body, data) || o.Parts != 3 || o.ContentType != "video/mp4" {
		t.Fatalf("assembled %v parts=%d", o != nil, func() int {
			if o == nil {
				return 0
			}
			return o.Parts
		}())
	}
	if f.Requests["mpu-create"] != 1 || f.Requests["mpu-upload"] != 3 || f.Requests["mpu-complete"] != 1 {
		t.Errorf("requests %v", f.Requests)
	}
	if len(f.Errors) != 0 {
		t.Fatalf("protocol problems: %v", f.Errors)
	}
}

func TestBlobPrivateStoreAndErrors(t *testing.T) {
	f := blobfake.New("privstore", false)
	defer f.Close()
	cl := blobClient(f)
	ctx := context.Background()
	if err := cl.Put(ctx, "secret.pdf", []byte("pdf"), gocdn.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	rc, _, err := cl.Get(ctx, "secret.pdf")
	if err != nil {
		t.Fatalf("a private blob is read with the token: %v", err)
	}
	rc.Close()

	// The access must match the store's.
	pub := blobClient(f)
	pub.BlobPublic = true
	if err := pub.Put(ctx, "x.txt", []byte("x"), gocdn.PutOptions{}); err == nil {
		t.Error("a public write to a private store should fail")
	}
	// A wrong token.
	bad := blobClient(f)
	bad.SecretKey = "vercel_blob_rw_privstore_wrong"
	err = bad.Put(ctx, "x.txt", []byte("x"), gocdn.PutOptions{})
	var se *gocdn.Error
	if !errors.As(err, &se) || se.Code != "forbidden" || !strings.HasPrefix(se.Error(), "Vercel Blob 403") {
		t.Fatalf("wrong token: %v", err)
	}
	// Configuration errors.
	for _, c := range []*gocdn.Client{
		{Kind: gocdn.KindVercelBlob, Bucket: "s"},
		{Kind: gocdn.KindVercelBlob, SecretKey: "t"},
		{Kind: gocdn.KindVercelBlob, Bucket: "s", SecretKey: "t", Endpoint: "http://example.com/api"},
	} {
		if c.Validate() == nil {
			t.Errorf("Validate accepted %+v", c)
		}
	}
	if err := (&gocdn.Client{Kind: gocdn.KindVercelBlob, Bucket: "s", SecretKey: "t"}).Validate(); err != nil {
		t.Errorf("the default API and host should validate: %v", err)
	}
}
