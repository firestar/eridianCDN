package winsvc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// ServiceName is the Windows service name; DisplayName is shown in services.msc.
const (
	ServiceName = "EridianNode"
	DisplayName = "Eridian Node"
	Description = "Eridian file replication and CDN node (agent, lookup, edge roles)."
)

// ConfigureOptions are the installer's inputs for a node configuration.
type ConfigureOptions struct {
	Path          string // configuration file to write
	DataDir       string
	Roles         []apiv1.Role // agent, lookup and/or edge
	ControllerURL string       // https URL of the controller node listener ("" with ControlListen)
	// ControlListen and ControllerCA configure the node control listener
	// the controller dials (card PD4: a server off the controller's LAN
	// never dials the controller).
	ControlListen string
	ControllerCA  string
	AgentListen   string // optional overrides; defaults from config.Example
	LookupListen  string
	EdgeListen    string
	Overwrite     bool // replace an existing file; otherwise it is kept (repair/upgrade)
}

// CreatedMarkerSuffix names the marker written next to a configuration file
// that Configure created (no file existed before). The installer's rollback
// action removes the configuration only when this marker is present, so a
// failed fresh install does not leave a stale file that a retry would keep;
// the commit action drops the marker once the install succeeds.
const CreatedMarkerSuffix = ".install-created"

// Configure writes a node configuration. It returns written=false when a file
// already exists and Overwrite is not set, so repair and upgrade keep operator
// edits. The result is validated before it is written. A newly created file
// gets a CreatedMarkerSuffix marker (see RollbackCreated, CommitCreated).
func Configure(o ConfigureOptions) (written bool, err error) {
	if o.Path == "" {
		return false, errors.New("configuration path required")
	}
	if len(o.Roles) == 0 {
		return false, errors.New("at least one role required")
	}
	for _, r := range o.Roles {
		if r != apiv1.RoleAgent && r != apiv1.RoleLookup && r != apiv1.RoleEdge {
			return false, fmt.Errorf("role %q cannot be installed as a node service", r)
		}
	}
	_, statErr := os.Stat(o.Path)
	existed := statErr == nil
	if existed && !o.Overwrite {
		// Kept (repair, upgrade, reinstall over preserved data). A marker
		// left by an interrupted earlier install must not let this
		// transaction's rollback delete the kept file.
		if err := removeIfExists(o.Path + CreatedMarkerSuffix); err != nil {
			return false, err
		}
		return false, nil
	}
	cfg := config.Example(o.Roles)
	if o.DataDir != "" {
		cfg.DataDir = o.DataDir
	}
	cfg.ControllerURL = o.ControllerURL
	if o.ControlListen != "" {
		cfg.ControlListener = &config.ControlListener{Listen: o.ControlListen, ControllerCA: o.ControllerCA}
	}
	if cfg.Agent != nil && o.AgentListen != "" {
		cfg.Agent.Listen = o.AgentListen
	}
	if cfg.Lookup != nil && o.LookupListen != "" {
		cfg.Lookup.Listen = o.LookupListen
	}
	if cfg.Edge != nil && o.EdgeListen != "" {
		cfg.Edge.Listen = o.EdgeListen
	}
	if err := cfg.Validate(); err != nil {
		return false, err
	}
	b, err := cfg.MarshalIndent()
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(o.Path), 0o700); err != nil {
		return false, err
	}
	tmp := o.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return false, err
	}
	if !existed {
		// Marker first: if writing the config then fails or the install
		// rolls back, the marker still tells rollback the file is ours.
		if err := os.WriteFile(o.Path+CreatedMarkerSuffix, nil, 0o600); err != nil {
			os.Remove(tmp)
			return false, err
		}
	} else if err := removeIfExists(o.Path + CreatedMarkerSuffix); err != nil {
		// Overwriting a pre-existing file: a stale marker must not let
		// rollback delete it.
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, o.Path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// RollbackCreated undoes Configure for a failed install: when the created
// marker exists it removes the configuration file and the marker and returns
// removed=true. Without a marker (the file pre-existed, e.g. preserved data or
// repair) nothing is touched.
func RollbackCreated(path string) (removed bool, err error) {
	if path == "" {
		return false, errors.New("configuration path required")
	}
	marker := path + CreatedMarkerSuffix
	if _, err := os.Stat(marker); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	for _, p := range []string{path + ".tmp", path, marker} {
		if err := removeIfExists(p); err != nil {
			return false, err
		}
	}
	return true, nil
}

// CommitCreated drops the created marker after a successful install so later
// transactions treat the configuration as pre-existing.
func CommitCreated(path string) error {
	if path == "" {
		return errors.New("configuration path required")
	}
	return removeIfExists(path + CreatedMarkerSuffix)
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// LogPath is the service log file under the data directory.
func LogPath(dataDir string) string { return filepath.Join(dataDir, "logs", "eridian.log") }
