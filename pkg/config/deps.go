package config

// DepsOptions is the options for the build command
type DepsOptions struct {
	// SkipRepos is the skip repos flag
	SkipRepos bool
	// Concurrency is the maximum number of concurrent helm processes to run
	Concurrency int
}

// NewDepsOptions creates a new Apply
func NewDepsOptions() *DepsOptions {
	return &DepsOptions{}
}

// DepsImpl is impl for applyOptions
type DepsImpl struct {
	*GlobalImpl
	*DepsOptions
}

// NewDepsImpl creates a new DepsImpl
func NewDepsImpl(g *GlobalImpl, b *DepsOptions) *DepsImpl {
	return &DepsImpl{
		GlobalImpl:  g,
		DepsOptions: b,
	}
}

// SkipRepos returns the skip deps
func (d *DepsImpl) SkipRepos() bool {
	return d.DepsOptions.SkipRepos
}

// IncludeNeeds returns the includeNeeds
func (d *DepsImpl) IncludeNeeds() bool {
	return false
}

// IncludeTransitiveNeeds returns the includeTransitiveNeeds
func (d *DepsImpl) IncludeTransitiveNeeds() bool {
	return false
}

// Concurrency returns the concurrency
func (c *DepsImpl) Concurrency() int {
	return resolveConcurrency(c.DepsOptions.Concurrency)
}
