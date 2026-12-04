package gin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func newTestExperimentConfig(name string) ExperimentConfig {
	return ExperimentConfig{
		Name:    name,
		Version: 1,
		Salt:    "stable-experiment-salt",
		Secret:  "stable-experiment-secret",
		Weights: ExperimentWeights{
			"new": 10,
			"old": 90,
		},
		HttpOnly: true,
	}
}

func experimentResponseCookie(response *http.Response, name string) *http.Cookie {
	for _, cookie := range response.Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func experimentAssignmentText(c *Context, name string) string {
	assignment, ok := ExperimentAssignmentFromContext(c, name)
	if !ok {
		return "missing"
	}
	return assignment.Variant + "|" + assignment.Unit + "|" + strconv.FormatUint(assignment.Version, 10)
}

func TestExperimentAssignmentIsDeterministic(t *testing.T) {
	cfgA := newTestExperimentConfig("nav")
	cfgB := newTestExperimentConfig("nav")
	cfgB.Weights = ExperimentWeights{}
	cfgB.Weights["old"] = 90
	cfgB.Weights["new"] = 10

	for index := 0; index < 2000; index++ {
		unit := fmt.Sprintf("unit-%d", index)
		assignmentA, err := cfgA.Assign(unit)
		if err != nil {
			t.Fatalf("Assign() error = %v", err)
		}
		assignmentB, err := cfgB.Assign(unit)
		if err != nil {
			t.Fatalf("Assign() error = %v", err)
		}
		if assignmentA.Variant != assignmentB.Variant {
			t.Fatalf("unit %q assigned to %q and %q", unit, assignmentA.Variant, assignmentB.Variant)
		}
	}
}

func TestExperimentWeightsSplitNewUnits(t *testing.T) {
	const samples = 10000
	testCases := []struct {
		name     string
		weights  ExperimentWeights
		minCount int
		maxCount int
	}{
		{name: "ten percent", weights: ExperimentWeights{"new": 10, "old": 90}, minCount: 800, maxCount: 1200},
		{name: "ninety five percent", weights: ExperimentWeights{"new": 95, "old": 5}, minCount: 9300, maxCount: 9700},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := newTestExperimentConfig("checkout")
			cfg.Weights = testCase.weights
			var newCount int
			for index := 0; index < samples; index++ {
				variant, err := cfg.Variant(fmt.Sprintf("fresh-unit-%d", index))
				if err != nil {
					t.Fatalf("Variant() error = %v", err)
				}
				if variant == "new" {
					newCount++
				}
			}

			// HMAC output is deterministic but uniformly distributed.
			if newCount < testCase.minCount || newCount > testCase.maxCount {
				t.Fatalf("new variant count = %d, want between %d and %d", newCount, testCase.minCount, testCase.maxCount)
			}
		})
	}
}

func TestGrayGroupingRestartPersistence(t *testing.T) {
	cfg := newTestExperimentConfig("nav")

	newServer := func(config ExperimentConfig) *Engine {
		engine := New()
		engine.Use(ExperimentMiddleware(config))
		engine.GET("/nav", func(c *Context) {
			c.String(http.StatusOK, experimentAssignmentText(c, config.Name))
		})
		return engine
	}

	first := newServer(cfg)
	recorder := httptest.NewRecorder()
	first.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/nav", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d", recorder.Code)
	}
	response := recorder.Result()
	cookie := experimentResponseCookie(response, defaultExperimentCookieName(cfg.Name))
	if cookie == nil {
		t.Fatal("first response did not set an experiment cookie")
	}
	firstAssignment := recorder.Body.String()

	// A refresh must reuse the exact same signed unit and assignment.
	refreshRecorder := httptest.NewRecorder()
	refreshRequest := httptest.NewRequest(http.MethodGet, "/nav", nil)
	refreshRequest.AddCookie(cookie)
	first.ServeHTTP(refreshRecorder, refreshRequest)
	if refreshRecorder.Body.String() != firstAssignment {
		t.Fatalf("refresh assignment = %q, want %q", refreshRecorder.Body.String(), firstAssignment)
	}
	if len(refreshRecorder.Result().Cookies()) != 0 {
		t.Fatal("valid assignment cookie was rewritten on refresh")
	}

	// Simulate a restart with new weights and a new config version. The old
	// visitor must keep the old cohort and the old assignment version.
	changed := cfg
	changed.Version = 2
	changed.Weights = ExperimentWeights{"new": 95, "old": 5}
	restarted := newServer(changed)
	restartRecorder := httptest.NewRecorder()
	restartRequest := httptest.NewRequest(http.MethodGet, "/nav", nil)
	restartRequest.AddCookie(cookie)
	restarted.ServeHTTP(restartRecorder, restartRequest)
	if restartRecorder.Body.String() != firstAssignment {
		t.Fatalf("restart assignment = %q, want %q", restartRecorder.Body.String(), firstAssignment)
	}
	if len(restartRecorder.Result().Cookies()) != 0 {
		t.Fatal("valid assignment cookie was rewritten after restart")
	}
}

func TestGrayGroupingLegacyCookieAdoption(t *testing.T) {
	testCases := []struct {
		name       string
		cookieName string
		value      string
		wantUnit   string
	}{
		{name: "plain value", cookieName: "nav", value: "new"},
		{name: "qualified value", cookieName: "nav", value: "nav:new"},
		{name: "json value", cookieName: "nav", value: url.QueryEscape(`{"group":"new"}`)},
		{name: "legacy unit", cookieName: "nav", value: "unit-1|new", wantUnit: "unit-1"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := newTestExperimentConfig("nav")
			engine := New()
			engine.Use(ExperimentMiddleware(cfg))
			engine.GET("/nav", func(c *Context) {
				c.String(http.StatusOK, experimentAssignmentText(c, cfg.Name))
			})

			request := httptest.NewRequest(http.MethodGet, "/nav", nil)
			request.AddCookie(&http.Cookie{Name: testCase.cookieName, Value: testCase.value})
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d", recorder.Code)
			}
			assignment := recorder.Body.String()
			if assignment == "missing" || len(assignment) == 0 {
				t.Fatal("legacy cookie was not adopted")
			}
			if !strings.HasPrefix(assignment, "new|") {
				t.Fatalf("legacy assignment = %q, want new variant", assignment)
			}

			cookie := experimentResponseCookie(recorder.Result(), defaultExperimentCookieName(cfg.Name))
			if cookie == nil {
				t.Fatal("legacy cookie was not upgraded")
			}
			runtime, err := newExperimentRuntime(cfg)
			if err != nil {
				t.Fatalf("newExperimentRuntime() error = %v", err)
			}
			payload, err := runtime.decodeCookie(cookie.Value)
			if err != nil {
				t.Fatalf("decodeCookie() error = %v", err)
			}
			if payload.Unit == "" || payload.Version != cfg.Version || payload.Variant != "new" {
				t.Fatalf("upgraded payload = %+v", payload)
			}
			if testCase.wantUnit != "" && payload.Unit != testCase.wantUnit {
				t.Fatalf("upgraded unit = %q, want %q", payload.Unit, testCase.wantUnit)
			}

			restarted := New()
			restarted.Use(ExperimentMiddleware(cfg))
			restarted.GET("/nav", func(c *Context) {
				c.String(http.StatusOK, experimentAssignmentText(c, cfg.Name))
			})
			secondRequest := httptest.NewRequest(http.MethodGet, "/nav", nil)
			secondRequest.AddCookie(cookie)
			secondRecorder := httptest.NewRecorder()
			restarted.ServeHTTP(secondRecorder, secondRequest)
			if secondRecorder.Body.String() != assignment {
				t.Fatalf("upgraded assignment = %q, want %q", secondRecorder.Body.String(), assignment)
			}
			if len(secondRecorder.Result().Cookies()) != 0 {
				t.Fatal("upgraded cookie was rewritten again")
			}
		})
	}
}

func TestGrayGroupingNavigationAndCheckout(t *testing.T) {
	navConfig := newTestExperimentConfig("nav")
	checkoutConfig := newTestExperimentConfig("checkout")
	checkoutConfig.Version = 7
	checkoutConfig.Weights = ExperimentWeights{"compact": 50, "full": 50}

	engine := New()
	engine.Use(ExperimentMiddleware(navConfig), ExperimentMiddleware(checkoutConfig))
	engine.GET("/both", func(c *Context) {
		c.String(http.StatusOK, experimentAssignmentText(c, "nav")+" ; "+experimentAssignmentText(c, "checkout"))
	})

	firstRecorder := httptest.NewRecorder()
	engine.ServeHTTP(firstRecorder, httptest.NewRequest(http.MethodGet, "/both", nil))
	if firstRecorder.Code != http.StatusOK {
		t.Fatalf("status = %d", firstRecorder.Code)
	}
	firstBody := firstRecorder.Body.String()
	navCookie := experimentResponseCookie(firstRecorder.Result(), defaultExperimentCookieName("nav"))
	checkoutCookie := experimentResponseCookie(firstRecorder.Result(), defaultExperimentCookieName("checkout"))
	if navCookie == nil || checkoutCookie == nil {
		t.Fatal("both experiments must set their own cookie")
	}
	if navCookie.Value == checkoutCookie.Value {
		t.Fatal("experiments shared an assignment cookie")
	}

	secondRequest := httptest.NewRequest(http.MethodGet, "/both", nil)
	secondRequest.AddCookie(navCookie)
	secondRequest.AddCookie(checkoutCookie)
	secondRecorder := httptest.NewRecorder()
	engine.ServeHTTP(secondRecorder, secondRequest)
	if secondRecorder.Body.String() != firstBody {
		t.Fatalf("second request assignment = %q, want %q", secondRecorder.Body.String(), firstBody)
	}
	if len(secondRecorder.Result().Cookies()) != 0 {
		t.Fatal("valid assignments were rewritten")
	}
}

func TestGrayGroupingCookieSurvives500(t *testing.T) {
	cfg := newTestExperimentConfig("checkout")
	engine := New()
	engine.Use(ExperimentMiddleware(cfg))
	engine.GET("/checkout", func(c *Context) {
		c.AbortWithStatus(http.StatusInternalServerError)
	})

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/checkout", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", recorder.Code)
	}
	cookie := experimentResponseCookie(recorder.Result(), defaultExperimentCookieName(cfg.Name))
	if cookie == nil {
		t.Fatal("500 response dropped the assignment cookie")
	}
	runtime, err := newExperimentRuntime(cfg)
	if err != nil {
		t.Fatalf("newExperimentRuntime() error = %v", err)
	}
	payload, err := runtime.decodeCookie(cookie.Value)
	if err != nil {
		t.Fatalf("decodeCookie() error = %v", err)
	}
	if payload.Unit == "" || payload.Version != cfg.Version {
		t.Fatalf("500 assignment payload = %+v", payload)
	}
}

func TestGrayGroupingCookieSurvivesPanic(t *testing.T) {
	cfg := newTestExperimentConfig("nav")
	engine := New()
	engine.Use(Recovery(), ExperimentMiddleware(cfg))
	engine.GET("/nav", func(_ *Context) {
		panic("handler exploded")
	})

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/nav", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", recorder.Code)
	}
	cookie := experimentResponseCookie(recorder.Result(), defaultExperimentCookieName(cfg.Name))
	if cookie == nil {
		t.Fatal("panic response dropped the assignment cookie")
	}
}

func TestExperimentTamperedCookieIsReplaced(t *testing.T) {
	cfg := newTestExperimentConfig("nav")
	runtime, err := newExperimentRuntime(cfg)
	if err != nil {
		t.Fatalf("newExperimentRuntime() error = %v", err)
	}
	original, err := runtime.encodeCookie(runtime.assignment("unit-1", "new", cfg.Version))
	if err != nil {
		t.Fatalf("encodeCookie() error = %v", err)
	}
	parts := strings.Split(original, ".")
	body := parts[1]
	last := body[len(body)-1]
	replacement := byte('x')
	if last == replacement {
		replacement = 'y'
	}
	parts[1] = body[:len(body)-1] + string(replacement)
	tampered := strings.Join(parts, ".")

	engine := New()
	engine.Use(ExperimentMiddleware(cfg))
	engine.GET("/nav", func(c *Context) {
		c.String(http.StatusOK, experimentAssignmentText(c, cfg.Name))
	})
	request := httptest.NewRequest(http.MethodGet, "/nav", nil)
	request.AddCookie(&http.Cookie{Name: defaultExperimentCookieName(cfg.Name), Value: tampered})
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	cookie := experimentResponseCookie(recorder.Result(), defaultExperimentCookieName(cfg.Name))
	if cookie == nil {
		t.Fatal("tampered cookie was not replaced")
	}
	if _, err := runtime.decodeCookie(cookie.Value); err != nil {
		t.Fatalf("replacement cookie is not signed correctly: %v", err)
	}
}

func TestExperimentUnitIsUnique(t *testing.T) {
	seen := make(map[string]struct{})
	for index := 0; index < 100; index++ {
		unit := NewExperimentUnit()
		if unit == "" {
			t.Fatal("NewExperimentUnit() returned an empty unit")
		}
		if _, exists := seen[unit]; exists {
			t.Fatalf("NewExperimentUnit() duplicated %q", unit)
		}
		seen[unit] = struct{}{}
	}
}

func TestExperimentConfigValidation(t *testing.T) {
	testCases := []struct {
		name string
		cfg  ExperimentConfig
	}{
		{name: "missing name", cfg: ExperimentConfig{Weights: ExperimentWeights{"a": 1}}},
		{name: "missing weights", cfg: ExperimentConfig{Name: "nav"}},
		{name: "negative weight", cfg: ExperimentConfig{Name: "nav", Weights: ExperimentWeights{"a": -1}}},
		{name: "zero weights", cfg: ExperimentConfig{Name: "nav", Weights: ExperimentWeights{"a": 0}}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if err := testCase.cfg.Validate(); err == nil {
				t.Fatal("Validate() returned nil, want error")
			}
		})
	}

	valid := newTestExperimentConfig("nav")
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestExperimentCookieHasAStableLifetime(t *testing.T) {
	cfg := newTestExperimentConfig("nav")
	cfg.MaxAge = 60
	runtime, err := newExperimentRuntime(cfg)
	if err != nil {
		t.Fatalf("newExperimentRuntime() error = %v", err)
	}
	cookie, err := runtime.cookieFor(runtime.assignment("unit-1", "new", cfg.Version))
	if err != nil {
		t.Fatalf("cookieFor() error = %v", err)
	}
	if cookie.MaxAge != 60 {
		t.Fatalf("MaxAge = %d, want 60", cookie.MaxAge)
	}
	if cookie.HttpOnly != cfg.HttpOnly {
		t.Fatalf("HttpOnly = %v, want %v", cookie.HttpOnly, cfg.HttpOnly)
	}
}
