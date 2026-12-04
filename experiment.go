package gin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
)

const (
	experimentWeightScale           = uint64(1_000_000)
	experimentDefaultCookieMaxAge   = 365 * 24 * 60 * 60
	experimentDefaultCookiePath     = "/"
	experimentBucketDomainSeparator = "gin.experiment.bucket"
)

// ExperimentWeights maps cohort names to their relative weights. Weights may
// be percentages (10, 90) or fractions (0.1, 0.9); they are normalized.
type ExperimentWeights = map[string]float64

// ExperimentConfig describes a single gray-release experiment.
//
// Version, Salt and Weights are the durable parts of the experiment. Version
// is stored in the signed assignment so it can be audited and upgraded later.
// Salt is the HMAC key used for bucketing, so every instance using the same
// experiment name, salt and unit produces the same cohort. Secret protects the
// assignment cookie; when empty it falls back to Salt.
type ExperimentConfig struct {
	Name              string
	Version           uint64
	Salt              string
	Secret            string
	Weights           ExperimentWeights
	CookieName        string
	LegacyCookieNames []string
	MaxAge            int
	Path              string
	Domain            string
	Secure            bool
	HttpOnly          bool
	SameSite          http.SameSite
}

// ExperimentAssignment is the stable result assigned to one browser unit.
// Version is the experiment config version that originally produced the
// assignment, not necessarily the version of the current server process.
type ExperimentAssignment struct {
	Experiment string
	Unit       string
	Variant    string
	Version    uint64
}

// Group returns the assigned cohort. It is an alias for Variant.
func (a ExperimentAssignment) Group() string {
	return a.Variant
}

// UnitID returns the stable unit identifier. It is an alias for Unit.
func (a ExperimentAssignment) UnitID() string {
	return a.Unit
}

type experimentRange struct {
	name  string
	upper uint64
}

type experimentRuntime struct {
	name          string
	version       uint64
	salt          []byte
	secret        []byte
	cookieName    string
	path          string
	domain        string
	maxAge        int
	secure        bool
	httpOnly      bool
	sameSite      http.SameSite
	legacyNames   []string
	ranges        []experimentRange
	knownVariants map[string]struct{}
	totalWeight   uint64
}

// Validate reports whether the experiment can be used to assign units.
func (cfg ExperimentConfig) Validate() error {
	_, err := newExperimentRuntime(cfg)
	return err
}

// Assign deterministically maps unit to a cohort using the current weights.
// The result is independent of process, machine or map iteration order.
func (cfg ExperimentConfig) Assign(unit string) (ExperimentAssignment, error) {
	rt, err := newExperimentRuntime(cfg)
	if err != nil {
		return ExperimentAssignment{}, err
	}
	return rt.assign(unit)
}

// Variant is a convenience wrapper around Assign that returns only the cohort.
func (cfg ExperimentConfig) Variant(unit string) (string, error) {
	assignment, err := cfg.Assign(unit)
	if err != nil {
		return "", err
	}
	return assignment.Variant, nil
}

// NewExperimentUnit creates an opaque, browser-stable unit identifier.
func NewExperimentUnit() string {
	unit, err := newExperimentUnit()
	if err != nil {
		panic(fmt.Sprintf("gin: cannot create experiment unit: %v", err))
	}
	return unit
}

func newExperimentUnit() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func newExperimentRuntime(cfg ExperimentConfig) (*experimentRuntime, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, errors.New("gin: experiment name is required")
	}
	if len(cfg.Weights) == 0 {
		return nil, errors.New("gin: experiment weights are required")
	}

	known := make(map[string]struct{}, len(cfg.Weights))
	names := make([]string, 0, len(cfg.Weights))
	for variant, weight := range cfg.Weights {
		if strings.TrimSpace(variant) == "" {
			return nil, errors.New("gin: experiment variant name is required")
		}
		if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
			return nil, fmt.Errorf("gin: experiment weight for %q must be finite and non-negative", variant)
		}
		known[variant] = struct{}{}
		names = append(names, variant)
	}
	sort.Strings(names)

	ranges := make([]experimentRange, 0, len(names))
	var total uint64
	for _, variant := range names {
		weight := cfg.Weights[variant]
		scaledFloat := math.Round(weight * float64(experimentWeightScale))
		if scaledFloat > float64(math.MaxUint64) {
			return nil, fmt.Errorf("gin: experiment weight for %q is too large", variant)
		}
		scaled := uint64(scaledFloat)
		if weight > 0 && scaled == 0 {
			scaled = 1
		}
		if scaled == 0 {
			continue
		}
		if total > math.MaxUint64-scaled {
			return nil, errors.New("gin: experiment weights overflow")
		}
		total += scaled
		ranges = append(ranges, experimentRange{name: variant, upper: total})
	}
	if total == 0 {
		return nil, errors.New("gin: at least one experiment weight must be positive")
	}

	salt := cfg.Salt
	if salt == "" {
		salt = name
	}
	secret := cfg.Secret
	if secret == "" {
		secret = salt
	}

	cookieName := cfg.CookieName
	if cookieName == "" {
		cookieName = defaultExperimentCookieName(name)
	}
	path := cfg.Path
	if path == "" {
		path = experimentDefaultCookiePath
	}
	maxAge := cfg.MaxAge
	if maxAge == 0 {
		maxAge = experimentDefaultCookieMaxAge
	}
	sameSite := cfg.SameSite
	if sameSite == 0 {
		sameSite = http.SameSiteLaxMode
	}

	legacy := make([]string, 0, len(cfg.LegacyCookieNames)+2)
	legacy = append(legacy, cfg.LegacyCookieNames...)
	legacy = append(legacy, cookieName, name)

	return &experimentRuntime{
		name:          name,
		version:       cfg.Version,
		salt:          []byte(salt),
		secret:        []byte(secret),
		cookieName:    cookieName,
		path:          path,
		domain:        cfg.Domain,
		maxAge:        maxAge,
		secure:        cfg.Secure,
		httpOnly:      cfg.HttpOnly,
		sameSite:      sameSite,
		legacyNames:   legacy,
		ranges:        ranges,
		knownVariants: known,
		totalWeight:   total,
	}, nil
}

func defaultExperimentCookieName(name string) string {
	var builder strings.Builder
	builder.WriteString("__exp_")
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			builder.WriteRune(r)
		default:
			builder.WriteByte('_')
		}
	}
	return builder.String()
}

func (rt *experimentRuntime) assign(unit string) (ExperimentAssignment, error) {
	if strings.TrimSpace(unit) == "" {
		return ExperimentAssignment{}, errors.New("gin: experiment unit is required")
	}
	bucket := rt.bucket(unit) % rt.totalWeight
	for _, class := range rt.ranges {
		if bucket < class.upper {
			return ExperimentAssignment{
				Experiment: rt.name,
				Unit:       unit,
				Variant:    class.name,
				Version:    rt.version,
			}, nil
		}
	}
	return ExperimentAssignment{}, errors.New("gin: experiment bucket did not match a variant")
}

func (rt *experimentRuntime) bucket(unit string) uint64 {
	mac := hmac.New(sha256.New, rt.salt)
	mac.Write([]byte(experimentBucketDomainSeparator))
	mac.Write([]byte{0})
	mac.Write([]byte(rt.name))
	mac.Write([]byte{0})
	mac.Write([]byte(unit))
	sum := mac.Sum(nil)
	return binary.BigEndian.Uint64(sum[:8])
}

func (rt *experimentRuntime) assignment(unit, variant string, version uint64) ExperimentAssignment {
	return ExperimentAssignment{
		Experiment: rt.name,
		Unit:       unit,
		Variant:    variant,
		Version:    version,
	}
}

func (rt *experimentRuntime) knowsVariant(variant string) bool {
	_, ok := rt.knownVariants[variant]
	return ok
}
