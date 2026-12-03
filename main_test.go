package main

import (
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"strings"
)

func TestStaticHandlerServesAssetsAndFallsBackToFlutterRoute(t *testing.T) {
	assets := fstest.MapFS{
		"web/dist/index.html":   &fstest.MapFile{Data: []byte("<!doctype html><title>Dramora</title>")},
		"web/dist/main.dart.js": &fstest.MapFile{Data: []byte("console.log('dramora')")},
	}
	handler, err := newStaticHandler(assets)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path string
		want string
	}{
		{path: "/", want: "<!doctype html>"},
		{path: "/episode/123", want: "<!doctype html>"},
		{path: "/main.dart.js", want: "console.log"},
	}
	for _, item := range cases {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest("GET", item.path, nil)
		handler.ServeHTTP(recorder, request)
		if recorder.Code != 200 {
			t.Errorf("%s returned status %d location=%q", item.path, recorder.Code, recorder.Header().Get("Location"))
		}
		if !strings.Contains(recorder.Body.String(), item.want) {
			t.Errorf("%s response does not contain %q: %s", item.path, item.want, recorder.Body.String())
		}
	}
}

func TestStaticHandlerRequiresEmbeddedIndex(t *testing.T) {
	_, err := newStaticHandler(fstest.MapFS{
		"web/dist/asset.js": &fstest.MapFile{Data: []byte("x")},
	})
	if err == nil {
		t.Fatal("expected an embedded index.html requirement")
	}
}
