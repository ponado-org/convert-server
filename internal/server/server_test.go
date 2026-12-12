package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"convert-server/internal/convert"
	"convert-server/internal/typst"
)

type fakeRenderer struct {
	pdf   []byte
	err   error
	calls int
	last  typst.Request
}

func (f *fakeRenderer) Render(req typst.Request) ([]byte, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return f.pdf, nil
}

type fakeConverter struct {
	result           convert.Result
	err              error
	calls            int
	last             convert.Request
	vipsEnabled      bool
	gotenbergEnabled bool
}

func (f *fakeConverter) Convert(req convert.Request) (convert.Result, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return convert.Result{}, f.err
	}
	return f.result, nil
}

func (f *fakeConverter) VipsEnabled() bool      { return f.vipsEnabled }
func (f *fakeConverter) GotenbergEnabled() bool { return f.gotenbergEnabled }

func newTestServer(renderer Renderer, converter Converter, opts Options) *Server {
	return New(renderer, converter, opts)
}

func TestHandleRenderJSON(t *testing.T) {
	fake := &fakeRenderer{pdf: []byte("PDF-BYTES")}
	s := newTestServer(fake, &fakeConverter{}, Options{TypstVersion: "typst test", MaxBodyBytes: 1 << 20})

	b64 := base64.StdEncoding.EncodeToString([]byte(`{"n":1}`))
	req := jsonRequest(`{"template":"= hi","files":{"/data.json":"` + b64 + `"}}`)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("content-type"); got != "application/pdf" {
		t.Fatalf("content-type = %q", got)
	}
	if rec.Body.String() != "PDF-BYTES" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if string(fake.last.Files["/data.json"]) != `{"n":1}` {
		t.Fatalf("renderer got files[/data.json] = %q", fake.last.Files["/data.json"])
	}
}

func TestHandleRenderMultipart(t *testing.T) {
	fake := &fakeRenderer{pdf: []byte("PDF-BYTES")}
	s := newTestServer(fake, &fakeConverter{}, Options{TypstVersion: "typst test", MaxBodyBytes: 1 << 20})

	req := multipartRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("template", "= hi")
		w, _ := mw.CreateFormFile("files", "data.json")
		_, _ = w.Write([]byte(`{"n":1}`))
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "PDF-BYTES" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if fake.last.Template != "= hi" || string(fake.last.Files["/data.json"]) != `{"n":1}` {
		t.Fatalf("renderer got %+v", fake.last)
	}
}

func TestHandleRenderRequiresTemplate(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonRequest(`{"files":{}}`))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleRenderErrorStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"compile error", errors.New("typst compile failed: boom"), http.StatusUnprocessableEntity},
		{"timeout", errors.New("typst compile timed out after 1000ms"), http.StatusRequestTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(&fakeRenderer{err: tc.err}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, jsonRequest(`{"template":"= hi"}`))

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("error body is not JSON: %v", err)
			}
			if !strings.Contains(body["error"], tc.err.Error()) {
				t.Fatalf("error = %q, want it to contain %q", body["error"], tc.err.Error())
			}
		})
	}
}

func TestHandleRenderRejectsOversizeBody(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 16})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonRequest(`{"template":"longer than sixteen bytes"}`))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

func TestHandleConvertMultipart(t *testing.T) {
	fake := &fakeConverter{result: convert.Result{
		Data:        []byte("PNG-BYTES"),
		ContentType: "image/png",
		Format:      "png",
	}}
	s := newTestServer(&fakeRenderer{}, fake, Options{MaxBodyBytes: 1 << 20})

	req := multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("to", "png")
		_ = mw.WriteField("page", "2")
		_ = mw.WriteField("dpi", "300")
		_ = mw.WriteField("maxWidth", "1200")
		_ = mw.WriteField("quality", "90")
		w, _ := mw.CreateFormFile("file", "photo.heic")
		_, _ = w.Write([]byte("HEIC-DATA"))
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("content-type"); got != "image/png" {
		t.Fatalf("content-type = %q", got)
	}
	if rec.Body.String() != "PNG-BYTES" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	last := fake.last
	if last.Filename != "photo.heic" || string(last.Data) != "HEIC-DATA" || last.To != "png" {
		t.Fatalf("converter got %+v", last)
	}
	if last.Page != 2 || last.DPI != 300 || last.MaxWidth != 1200 || last.Quality != 90 {
		t.Fatalf("converter options = %+v", last)
	}
}

func TestHandleConvertTypst(t *testing.T) {
	renderer := &fakeRenderer{pdf: []byte("%PDF-TYPST")}
	converter := &fakeConverter{}
	s := newTestServer(renderer, converter, Options{MaxBodyBytes: 1 << 20})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("to", "pdf")
		w, _ := mw.CreateFormFile("file", "template.typ")
		_, _ = w.Write([]byte("#set text(size: 12pt)"))
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("content-type"); got != "application/pdf" {
		t.Fatalf("content-type = %q", got)
	}
	if rec.Body.String() != "%PDF-TYPST" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if converter.calls != 0 {
		t.Fatalf("converter called %d times, want 0", converter.calls)
	}
	if renderer.last.Template != "#set text(size: 12pt)" {
		t.Fatalf("renderer template = %q", renderer.last.Template)
	}
}

func TestHandleConvertTypstRejectsNonPdfTarget(t *testing.T) {
	renderer := &fakeRenderer{}
	s := newTestServer(renderer, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("to", "png")
		w, _ := mw.CreateFormFile("file", "template.typ")
		_, _ = w.Write([]byte("#set text(size: 12pt)"))
	}))

	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", rec.Code)
	}
	if renderer.calls != 0 {
		t.Fatalf("renderer called %d times, want 0", renderer.calls)
	}
}

func TestHandleConvertTypstByFrom(t *testing.T) {
	renderer := &fakeRenderer{pdf: []byte("%PDF-TYPST")}
	s := newTestServer(renderer, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("from", "typ")
		_ = mw.WriteField("to", "pdf")
		w, _ := mw.CreateFormFile("file", "in-memory.bin")
		_, _ = w.Write([]byte("= Hello"))
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if renderer.last.Template != "= Hello" {
		t.Fatalf("renderer template = %q", renderer.last.Template)
	}
}

func TestHandleConvertFromOverride(t *testing.T) {
	fake := &fakeConverter{result: convert.Result{
		Data:        []byte("PDF-BYTES"),
		ContentType: "application/pdf",
		Format:      "pdf",
	}}
	s := newTestServer(&fakeRenderer{}, fake, Options{MaxBodyBytes: 1 << 20})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("from", "docx")
		_ = mw.WriteField("to", "pdf")
		w, _ := mw.CreateFormFile("file", "in-memory.bin")
		_, _ = w.Write([]byte("DOCX-DATA"))
	}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if fake.last.InputFormat != "docx" {
		t.Fatalf("converter got InputFormat = %q", fake.last.InputFormat)
	}
}

func TestHandleConvertJSON(t *testing.T) {
	fake := &fakeConverter{result: convert.Result{
		Data:        []byte("PDF-BYTES"),
		ContentType: "application/pdf",
		Format:      "pdf",
	}}
	s := newTestServer(&fakeRenderer{}, fake, Options{MaxBodyBytes: 1 << 20})

	b64 := base64.StdEncoding.EncodeToString([]byte("DOCX-DATA"))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonConvertRequest(
		`{"filename":"report.docx","data":"`+b64+`","to":"pdf","timeoutMs":5000}`,
	))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "PDF-BYTES" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if fake.last.Filename != "report.docx" || string(fake.last.Data) != "DOCX-DATA" || fake.last.To != "pdf" {
		t.Fatalf("converter got %+v", fake.last)
	}
}

func TestHandleConvertRequiresFile(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("to", "pdf")
	}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleConvertInvalidTarget(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
		_ = mw.WriteField("to", "gif")
		w, _ := mw.CreateFormFile("file", "a.png")
		_, _ = w.Write([]byte("PNG"))
	}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleConvertErrorStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"unsupported", fmt.Errorf("%w: rar", convert.ErrUnsupported), http.StatusUnsupportedMediaType},
		{"timeout", fmt.Errorf("%w: vips", convert.ErrTimeout), http.StatusRequestTimeout},
		{"not configured", fmt.Errorf("%w: gotenberg", convert.ErrNotConfigured), http.StatusNotImplemented},
		{"backend", fmt.Errorf("%w: gotenberg 500", convert.ErrBackend), http.StatusBadGateway},
		{"conversion", errors.New("vips copy failed"), http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(&fakeRenderer{}, &fakeConverter{err: tc.err}, Options{MaxBodyBytes: 1 << 20})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, multipartConvertRequest(t, func(mw *multipart.Writer) {
				w, _ := mw.CreateFormFile("file", "a.png")
				_, _ = w.Write([]byte("PNG"))
			}))

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestGotenbergProxyForwardsForms(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotQuery  string
		gotBody   string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("content-type", "application/pdf")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("MERGED"))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{
		MaxBodyBytes: 1 << 20,
		GotenbergURL: target,
	})
	req := httptest.NewRequest(http.MethodPost,
		"/gotenberg/forms/pdf/merge?trace=1", strings.NewReader("PDF-BYTES"))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/forms/pdf/merge" || gotQuery != "trace=1" {
		t.Fatalf("upstream got %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	if gotBody != "PDF-BYTES" {
		t.Fatalf("upstream body = %q", gotBody)
	}
	if rec.Body.String() != "MERGED" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("content-type"); got != "application/pdf" {
		t.Fatalf("content-type = %q", got)
	}
}

func TestGotenbergProxyDisabled(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gotenberg/forms/pdf/merge", nil))

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
}

func TestGotenbergProxyRejectsOversizeBody(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{
		MaxBodyBytes: 4,
		GotenbergURL: target,
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "/gotenberg/forms/pdf/merge", strings.NewReader("TOO-LONG")))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if called {
		t.Fatal("oversize request reached the upstream")
	}
}

func TestHealthVersionFormats(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{
		vipsEnabled:      true,
		gotenbergEnabled: true,
	}, Options{
		ServiceVersion: "1.2.3",
		TypstVersion:   "typst 0.15.1",
		VipsVersion:    "vips-8.18.7",
		MaxBodyBytes:   1 << 20,
	})

	health := httptest.NewRecorder()
	s.Handler().ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
	if health.Code != http.StatusOK || health.Body.String() != "ok\n" {
		t.Fatalf("health = %d %q", health.Code, health.Body.String())
	}

	version := httptest.NewRecorder()
	s.Handler().ServeHTTP(version, httptest.NewRequest(http.MethodGet, "/version", nil))
	var body map[string]string
	if err := json.Unmarshal(version.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["service"] != Name || body["typst"] != "typst 0.15.1" || body["version"] != "1.2.3" {
		t.Fatalf("version = %v", body)
	}
	if body["vips"] != "vips-8.18.7" || body["gotenberg"] != "enabled" {
		t.Fatalf("version = %v", body)
	}

	formats := httptest.NewRecorder()
	s.Handler().ServeHTTP(formats, httptest.NewRequest(http.MethodGet, "/formats", nil))
	var caps struct {
		Inputs struct {
			Image    []string `json:"image"`
			Document []string `json:"document"`
			PDF      []string `json:"pdf"`
		} `json:"inputs"`
		Outputs   []string `json:"outputs"`
		Gotenberg bool     `json:"gotenberg"`
	}
	if err := json.Unmarshal(formats.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if !contains(caps.Inputs.Image, "heic") || !contains(caps.Inputs.Document, "docx") {
		t.Fatalf("formats = %+v", caps)
	}
	if !contains(caps.Outputs, "pdf") || !caps.Gotenberg {
		t.Fatalf("formats = %+v", caps)
	}
}

func TestFormatsTypstOnly(t *testing.T) {
	s := newTestServer(&fakeRenderer{}, &fakeConverter{}, Options{MaxBodyBytes: 1 << 20})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/formats", nil))
	var caps struct {
		Inputs struct {
			Image    []string `json:"image"`
			Document []string `json:"document"`
			PDF      []string `json:"pdf"`
		} `json:"inputs"`
		Outputs   []string `json:"outputs"`
		Vips      bool     `json:"vips"`
		Gotenberg bool     `json:"gotenberg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps.Vips || caps.Gotenberg {
		t.Fatalf("backends = %+v", caps)
	}
	if caps.Inputs.Image != nil || caps.Inputs.Document != nil {
		t.Fatalf("inputs = %+v", caps.Inputs)
	}
	if len(caps.Outputs) != 1 || caps.Outputs[0] != "pdf" {
		t.Fatalf("outputs = %v", caps.Outputs)
	}
	if len(caps.Inputs.PDF) != 1 || caps.Inputs.PDF[0] != "pdf" {
		t.Fatalf("pdf inputs = %v", caps.Inputs.PDF)
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
