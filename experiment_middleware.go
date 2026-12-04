package gin

// ExperimentContextKey is the context key used to store an experiment
// assignment. Use ExperimentAssignmentFromContext instead of reading it
// directly.
type ExperimentContextKey struct {
	Name string
}

// ExperimentMiddleware resolves a gray-release assignment for every request.
//
// The signed unit cookie is the source of truth. When it is absent or uses a
// legacy raw format, a stable unit is created, assigned with HMAC-SHA256 and
// written back. A valid signed assignment is never rewritten, so changing
// weights or version does not move an existing visitor.
//
// The cookie is queued before the handler chain runs. That matters for error
// responses: even when a handler aborts with a 500 after the middleware runs,
// the assignment still has a Set-Cookie header in the response.
func ExperimentMiddleware(cfg ExperimentConfig) HandlerFunc {
	handler, err := NewExperimentMiddleware(cfg)
	if err != nil {
		panic("gin: invalid experiment config: " + err.Error())
	}
	return handler
}

// NewExperimentMiddleware validates cfg and returns the experiment middleware.
func NewExperimentMiddleware(cfg ExperimentConfig) (HandlerFunc, error) {
	runtime, err := newExperimentRuntime(cfg)
	if err != nil {
		return nil, err
	}

	return func(c *Context) {
		assignment, writeCookie, err := runtime.resolve(c.Request)
		if err != nil {
			_ = c.Error(err)
			c.Next()
			return
		}

		c.Set(ExperimentContextKey{Name: runtime.name}, assignment)
		if writeCookie {
			cookie, err := runtime.cookieFor(assignment)
			if err != nil {
				_ = c.Error(err)
			} else {
				c.SetCookieData(cookie)
			}
		}
		c.Next()
	}, nil
}

// Experiment is an alias for ExperimentMiddleware.
func Experiment(cfg ExperimentConfig) HandlerFunc {
	return ExperimentMiddleware(cfg)
}

// ExperimentAssignmentFromContext returns the assignment for the named
// experiment. A request may carry assignments for several experiments, such as
// navigation and checkout, so the name is required.
func ExperimentAssignmentFromContext(c *Context, name string) (ExperimentAssignment, bool) {
	if c == nil {
		return ExperimentAssignment{}, false
	}
	value, ok := c.Get(ExperimentContextKey{Name: name})
	if !ok {
		return ExperimentAssignment{}, false
	}
	assignment, ok := value.(ExperimentAssignment)
	return assignment, ok
}

// ExperimentFromContext is an alias for ExperimentAssignmentFromContext.
func ExperimentFromContext(c *Context, name string) (ExperimentAssignment, bool) {
	return ExperimentAssignmentFromContext(c, name)
}

// GetExperimentAssignment is an alias for ExperimentAssignmentFromContext.
func GetExperimentAssignment(c *Context, name string) (ExperimentAssignment, bool) {
	return ExperimentAssignmentFromContext(c, name)
}
