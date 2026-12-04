// Package experiment exposes Gin's sticky gray-release middleware under a
// dedicated import path.
package experiment

import "github.com/gin-gonic/gin"

type (
	// Config describes one experiment. It is an alias for gin.ExperimentConfig.
	Config = gin.ExperimentConfig
	// Weights maps cohort names to relative weights.
	Weights = gin.ExperimentWeights
	// Assignment is the stable result assigned to a browser unit.
	Assignment = gin.ExperimentAssignment
	// ContextKey is the key used to store an assignment in a gin.Context.
	ContextKey = gin.ExperimentContextKey
)

// Middleware returns the sticky gray-release middleware for cfg.
func Middleware(cfg Config) gin.HandlerFunc {
	return gin.ExperimentMiddleware(cfg)
}

// NewMiddleware validates cfg and returns the experiment middleware.
func NewMiddleware(cfg Config) (gin.HandlerFunc, error) {
	return gin.NewExperimentMiddleware(cfg)
}

// Handler is an alias for Middleware.
func Handler(cfg Config) gin.HandlerFunc {
	return Middleware(cfg)
}

// NewUnit creates an opaque, browser-stable unit identifier.
func NewUnit() string {
	return gin.NewExperimentUnit()
}

// Assign deterministically maps unit to a cohort using cfg.
func Assign(cfg Config, unit string) (Assignment, error) {
	return cfg.Assign(unit)
}

// FromContext returns the assignment for the named experiment.
func FromContext(c *gin.Context, name string) (Assignment, bool) {
	return gin.ExperimentAssignmentFromContext(c, name)
}

// AssignmentFromContext is an alias for FromContext.
func AssignmentFromContext(c *gin.Context, name string) (Assignment, bool) {
	return FromContext(c, name)
}
