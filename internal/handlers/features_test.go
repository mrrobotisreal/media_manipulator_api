package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
)

func featuresGet(t *testing.T, f Features) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewFeaturesHandler(f).Register(r.Group("/api"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/features", nil))
	return w
}

// MM190: every combination of the two switches is a 200 with the exact body,
// both keys always present (false is never omitted).
func TestFeatures_ReportsBothSwitchStates(t *testing.T) {
	cases := []struct {
		in   Features
		want string
	}{
		{Features{}, `{"reviews":false,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Feedback: true}, `{"reviews":false,"feedback":true,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Reviews: true}, `{"reviews":true,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Reviews: true, Feedback: true}, `{"reviews":true,"feedback":true,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Speakers: true}, `{"reviews":false,"feedback":false,"stems6":false,"speakers":true,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Connector: true}, `{"reviews":false,"feedback":false,"stems6":false,"speakers":false,"connector":true,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
		{Features{Voices: true}, `{"reviews":false,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":true,"upscale8x":false,"upscaleMaxOutputPixels":0}`},
	}
	for _, tc := range cases {
		w := featuresGet(t, tc.in)
		if w.Code != http.StatusOK {
			t.Fatalf("%+v: code %d", tc.in, w.Code)
		}
		if w.Body.String() != tc.want {
			t.Errorf("%+v: body %s, want %s", tc.in, w.Body.String(), tc.want)
		}
		var got Features
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, tc.in) {
			t.Errorf("%+v: round trip %+v (%v)", tc.in, got, err)
		}
	}
}

// MM190 decision 1: Cache-Control: public, max-age=300, and JSON.
func TestFeatures_CacheHeader(t *testing.T) {
	w := featuresGet(t, Features{Feedback: true})
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
}

// MM195: upscale8x, each model's 8x method while it is on, and the result
// limit. The methods are omitted while 8x is off.
func TestFeatures_ReportsUpscale(t *testing.T) {
	w := featuresGet(t, Features{Upscale8x: true, Upscale8xMethod: map[string]string{"realesrgan-x4plus": "x4x4half"}, UpscaleMaxOutputPixels: 67108864,
		Upscale2xMethod: map[string]string{"realesrgan-x4plus": "x4half", "realesr-animevideov3": "native"}})
	want := `{"reviews":false,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":true,"upscale8xMethod":{"realesrgan-x4plus":"x4x4half"},"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half"}}`
	if w.Body.String() != want {
		t.Fatalf("body %s, want %s", w.Body.String(), want)
	}
}
