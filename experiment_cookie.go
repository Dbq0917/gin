package gin

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const experimentCookieFormatVersion = "v1"

type experimentCookiePayload struct {
	Format     string `json:"v"`
	Experiment string `json:"n"`
	Version    uint64 `json:"ver"`
	Unit       string `json:"u"`
	Variant    string `json:"g"`
}

func (rt *experimentRuntime) resolve(req *http.Request) (ExperimentAssignment, bool, error) {
	if value, ok := requestCookie(req, rt.cookieName); ok {
		if payload, err := rt.decodeCookie(value); err == nil {
			if rt.knowsVariant(payload.Variant) {
				return rt.assignment(payload.Unit, payload.Variant, payload.Version), false, nil
			}

			// The signed unit is still trustworthy, but its cohort is no longer
			// configured. Keep the browser stable and re-bucket only the cohort.
			assignment, err := rt.assign(payload.Unit)
			if err != nil {
				return ExperimentAssignment{}, false, err
			}
			return assignment, true, nil
		}
	}

	if unit, variant, ok := rt.findLegacy(req); ok {
		if unit == "" {
			var err error
			unit, err = newExperimentUnit()
			if err != nil {
				return ExperimentAssignment{}, false, err
			}
		}
		return rt.assignment(unit, variant, rt.version), true, nil
	}

	unit, err := newExperimentUnit()
	if err != nil {
		return ExperimentAssignment{}, false, err
	}
	assignment, err := rt.assign(unit)
	if err != nil {
		return ExperimentAssignment{}, false, err
	}
	return assignment, true, nil
}

func (rt *experimentRuntime) cookieFor(assignment ExperimentAssignment) (*http.Cookie, error) {
	value, err := rt.encodeCookie(assignment)
	if err != nil {
		return nil, err
	}
	return &http.Cookie{
		Name:     rt.cookieName,
		Value:    value,
		Path:     rt.path,
		Domain:   rt.domain,
		MaxAge:   rt.maxAge,
		Secure:   rt.secure,
		HttpOnly: rt.httpOnly,
		SameSite: rt.sameSite,
	}, nil
}

func (rt *experimentRuntime) encodeCookie(assignment ExperimentAssignment) (string, error) {
	payload := experimentCookiePayload{
		Format:     experimentCookieFormatVersion,
		Experiment: rt.name,
		Version:    assignment.Version,
		Unit:       assignment.Unit,
		Variant:    assignment.Variant,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(body)
	signature := rt.signCookieBody(encoded)
	return experimentCookieFormatVersion + "." + encoded + "." + signature, nil
}

func (rt *experimentRuntime) decodeCookie(value string) (experimentCookiePayload, error) {
	value = unescapeExperimentCookie(value)
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] != experimentCookieFormatVersion {
		return experimentCookiePayload{}, errors.New("gin: malformed experiment cookie")
	}
	if !hmac.Equal([]byte(parts[2]), []byte(rt.signCookieBody(parts[1]))) {
		return experimentCookiePayload{}, errors.New("gin: invalid experiment cookie signature")
	}

	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return experimentCookiePayload{}, err
	}
	var payload experimentCookiePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return experimentCookiePayload{}, err
	}
	if payload.Format != experimentCookieFormatVersion {
		return experimentCookiePayload{}, fmt.Errorf("gin: unsupported experiment cookie format %q", payload.Format)
	}
	if payload.Experiment != rt.name {
		return experimentCookiePayload{}, errors.New("gin: experiment cookie belongs to another experiment")
	}
	if payload.Unit == "" || payload.Variant == "" {
		return experimentCookiePayload{}, errors.New("gin: experiment cookie has no unit or variant")
	}
	return payload, nil
}

func (rt *experimentRuntime) signCookieBody(body string) string {
	mac := hmac.New(sha256.New, rt.secret)
	mac.Write([]byte(experimentCookieFormatVersion))
	mac.Write([]byte("."))
	mac.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (rt *experimentRuntime) findLegacy(req *http.Request) (string, string, bool) {
	cookies := req.Cookies()
	byName := make(map[string]string, len(cookies))
	for _, cookie := range cookies {
		if _, exists := byName[cookie.Name]; !exists {
			byName[cookie.Name] = cookie.Value
		}
	}

	for _, name := range rt.legacyNames {
		value, ok := byName[name]
		if !ok {
			continue
		}
		unit, variant, ok := rt.parseLegacyValue(value, rt.variantFromCookieName(name))
		if ok {
			return unit, variant, true
		}
	}

	for _, cookie := range cookies {
		variant := rt.variantFromCookieName(cookie.Name)
		if variant == "" || !strings.HasPrefix(cookie.Name, rt.name+":") {
			continue
		}
		unit, parsedVariant, ok := rt.parseLegacyValue(cookie.Value, variant)
		if ok {
			return unit, parsedVariant, true
		}
	}
	return "", "", false
}

func (rt *experimentRuntime) variantFromCookieName(name string) string {
	index := strings.LastIndexByte(name, ':')
	if index < 0 {
		return ""
	}
	variant := name[index+1:]
	if !rt.knowsVariant(variant) {
		return ""
	}
	return variant
}

func (rt *experimentRuntime) parseLegacyValue(value, forcedVariant string) (string, string, bool) {
	value = strings.TrimSpace(unescapeExperimentCookie(value))
	if value == "" || strings.HasPrefix(value, experimentCookieFormatVersion+".") {
		if forcedVariant != "" {
			return "", forcedVariant, true
		}
		return "", "", false
	}

	if unit, variant, ok := rt.parseLegacyJSON(value); ok {
		return unit, variant, true
	}
	if unit, variant, ok := rt.parseLegacyQuery(value); ok {
		return unit, variant, true
	}

	if forcedVariant != "" {
		if rt.knowsVariant(value) {
			return "", value, true
		}
		if isLegacyFlag(value) {
			return "", forcedVariant, true
		}
		return value, forcedVariant, true
	}

	if rt.knowsVariant(value) {
		return "", value, true
	}

	for _, separator := range []string{"|", ",", ";", ":", ".", "/"} {
		parts := strings.Split(value, separator)
		if len(parts) < 2 {
			continue
		}
		for index, part := range parts {
			part = strings.TrimSpace(part)
			if !rt.knowsVariant(part) {
				continue
			}
			unitParts := append([]string{}, parts[:index]...)
			unitParts = append(unitParts, parts[index+1:]...)
			unit := strings.TrimSpace(strings.Join(unitParts, separator))
			if unit == rt.name {
				unit = ""
			}
			return unit, part, true
		}
	}
	return "", "", false
}

func (rt *experimentRuntime) parseLegacyJSON(value string) (string, string, bool) {
	if !strings.HasPrefix(value, "{") {
		return "", "", false
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(value), &object); err != nil {
		return "", "", false
	}

	var unit, variant string
	for _, key := range []string{"unit", "unit_id", "unitId", "uid", "id"} {
		if raw, ok := object[key]; ok {
			if parsed, ok := legacyString(raw); ok {
				unit = parsed
				break
			}
		}
	}
	for _, key := range []string{"variant", "group", "cohort", "bucket", "value"} {
		if raw, ok := object[key]; ok {
			if parsed, ok := legacyString(raw); ok && rt.knowsVariant(parsed) {
				variant = parsed
				break
			}
		}
	}
	if variant == "" {
		return "", "", false
	}
	return unit, variant, true
}

func (rt *experimentRuntime) parseLegacyQuery(value string) (string, string, bool) {
	if !strings.Contains(value, "=") {
		return "", "", false
	}
	values, err := url.ParseQuery(value)
	if err != nil {
		return "", "", false
	}
	var unit, variant string
	for _, key := range []string{"unit", "unit_id", "unitId", "uid", "id"} {
		if parsed := values.Get(key); parsed != "" {
			unit = parsed
			break
		}
	}
	for _, key := range []string{"variant", "group", "cohort", "bucket", "value"} {
		if parsed := values.Get(key); rt.knowsVariant(parsed) {
			variant = parsed
			break
		}
	}
	if variant == "" {
		return "", "", false
	}
	return unit, variant, true
}

func legacyString(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case json.Number:
		return typed.String(), true
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}

func isLegacyFlag(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

func requestCookie(req *http.Request, name string) (string, bool) {
	if req == nil {
		return "", false
	}
	cookie, err := req.Cookie(name)
	if err != nil {
		return "", false
	}
	return cookie.Value, true
}

func unescapeExperimentCookie(value string) string {
	unescaped, err := url.QueryUnescape(value)
	if err != nil {
		return value
	}
	return unescaped
}
