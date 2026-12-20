package v1

type SetupSettings struct {
	Complete     bool   `json:"complete"`
	PublicOrigin string `json:"publicOrigin"`
}

type SetupState struct {
	SetupSettings
	ProbeID              string `json:"probeId"`
	BundleConfigured     bool   `json:"bundleConfigured"`
	SnapshotBuildEnabled bool   `json:"snapshotBuildEnabled"`
}

type SetupSnapshot struct {
	AccountID string `json:"accountId"`
	State     string `json:"state"`
	Detail    string `json:"detail,omitempty"`
}
