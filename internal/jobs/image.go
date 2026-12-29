package jobs

// ImageSpec records the caller's destinations and requirements separately
// from the model's report. The model never chooses where the worker writes.
type ImageSpec struct {
	Out         string   `json:"out"`
	Sources     []string `json:"sources"`
	Shape       string   `json:"shape,omitempty"`
	Transparent bool     `json:"transparent,omitempty"`
	Checks      []string `json:"checks"`
}
