package lake

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"brevis.sh/brevis/sdk/iceberg"
)

// Connection is a lake as the project's brevis.yaml declares it: the Iceberg
// catalog the models read and land in, and where DuckDB finds httpfs.
type Connection struct {
	Catalog    iceberg.Catalog
	Extensions string

	// Maintenance is what `brevis-sql-lake maintain` does to each model's
	// table: sdk/iceberg's DefaultMaintenance, the gateway's, with what the
	// entry's `maintain:` block changes.
	Maintenance iceberg.Maintenance
}

// declared is one `connections:` entry with `dialect: lake`. The catalog
// block is the gateway's `catalogs:` entry, field for field, so a lake the
// gateway lands in is declared here in the same words.
type declared struct {
	Name    string `yaml:"name"`
	Dialect string `yaml:"dialect"`
	Catalog struct {
		Type           string            `yaml:"type"`
		URI            string            `yaml:"uri"`
		Warehouse      string            `yaml:"warehouse"`
		DSNFrom        string            `yaml:"dsn_from"`
		CredentialFrom string            `yaml:"credential_from"`
		TokenFrom      string            `yaml:"token_from"`
		IO             map[string]string `yaml:"io"`
	} `yaml:"catalog"`
	Extensions string `yaml:"extensions"`
	Maintain   struct {
		ExpireOlderThan  string `yaml:"expire_older_than"`
		RetainLast       *int   `yaml:"retain_last"`
		OrphansOlderThan string `yaml:"orphans_older_than"`
	} `yaml:"maintain"`
}

// LoadConnection reads the connection named name from the registry at path.
//
// THE CONNECTION'S NAME IS THE CATALOG'S NAME. In a SQL catalog it is the
// catalog_name the tables are registered under, so a lake the gateway lands
// in as `lake` is read here through a connection named `lake`.
func LoadConnection(path, name string) (Connection, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the project's own registry file
	if err != nil {
		return Connection{}, fmt.Errorf("the connection registry could not be read: %w", err)
	}
	var file struct {
		Connections []declared `yaml:"connections"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		// The parser can quote the line, and a line here may hold a pasted secret.
		return Connection{}, fmt.Errorf("%s is not a file this can read: its `connections:` block does not parse", path)
	}
	var names []string
	for _, d := range file.Connections {
		if d.Name != name {
			names = append(names, d.Name)
			continue
		}
		if d.Dialect != "lake" {
			return Connection{}, fmt.Errorf("the connection %q is %q; brevis-sql-lake builds on a connection with `dialect: lake`", name, d.Dialect)
		}
		return d.resolve()
	}
	return Connection{}, fmt.Errorf("--connection %s: %s declares %s", name, path, list(names))
}

func (d declared) resolve() (Connection, error) {
	at := "connections." + d.Name + ".catalog"
	c := d.Catalog
	out := iceberg.Catalog{Name: d.Name, Type: iceberg.CatalogType(c.Type), URI: c.URI, Warehouse: c.Warehouse}
	switch out.Type {
	case iceberg.SQL, iceberg.SQLite:
		if c.DSNFrom == "" {
			return Connection{}, fmt.Errorf("`%s.dsn_from` is empty: a %s catalog is a database, and this names no variable holding where it is", at, c.Type)
		}
	case iceberg.REST:
		if strings.TrimSpace(c.URI) == "" {
			return Connection{}, fmt.Errorf("`%s.uri` is empty: a REST catalog is a server, and this names none", at)
		}
	default:
		return Connection{}, fmt.Errorf("`%s.type` is %q (use %s, %s or %s)", at, c.Type, iceberg.SQL, iceberg.SQLite, iceberg.REST)
	}

	var err error
	if out.DSN, err = env(at+".dsn_from", c.DSNFrom); err != nil {
		return Connection{}, err
	}
	if out.Credential, err = env(at+".credential_from", c.CredentialFrom); err != nil {
		return Connection{}, err
	}
	if out.Token, err = env(at+".token_from", c.TokenFrom); err != nil {
		return Connection{}, err
	}
	out.IO = make(map[string]string, len(c.IO))
	for k, v := range c.IO {
		prop, secret := strings.CutSuffix(k, "_from")
		if !secret {
			if holdsASecret(k) {
				return Connection{}, fmt.Errorf("`%s.io.%s` would put a credential in a file that is in git: "+
					"write `%s_from` and the name of the variable that holds it", at, k, k)
			}
			out.IO[k] = v
			continue
		}
		if out.IO[prop], err = env(at+".io."+k, v); err != nil {
			return Connection{}, err
		}
	}
	mt, err := d.maintenance()
	if err != nil {
		return Connection{}, err
	}
	return Connection{Catalog: out, Extensions: d.Extensions, Maintenance: mt}, nil
}

// maintenance is DefaultMaintenance with the `maintain:` block's changes. The
// ages are Go durations, 168h and not 7d; the limits on them (at least one
// snapshot kept, orphans at least a day old) are Maintain's, checked when it
// runs and named there.
func (d declared) maintenance() (iceberg.Maintenance, error) {
	at := "connections." + d.Name + ".maintain"
	m, b := iceberg.DefaultMaintenance(), d.Maintain
	for _, f := range []struct {
		key, raw string
		to       *time.Duration
	}{
		{"expire_older_than", b.ExpireOlderThan, &m.ExpireOlderThan},
		{"orphans_older_than", b.OrphansOlderThan, &m.OrphansOlderThan},
	} {
		if f.raw == "" {
			continue
		}
		v, err := time.ParseDuration(f.raw)
		if err != nil || v < 0 {
			return m, fmt.Errorf("`%s.%s` is %q: write an age as 168h or 30m, and 0 to turn the step off", at, f.key, f.raw)
		}
		*f.to = v
	}
	if b.RetainLast != nil {
		m.RetainLast = *b.RetainLast
	}
	return m, nil
}

// env reads the variable a *_from field names; an empty name is a field the
// file did not set, and an unset variable is an error naming both.
func env(field, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	v, set := os.LookupEnv(name)
	if !set || strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("`%s` names %s, which is empty", field, name)
	}
	return v, nil
}

// holdsASecret is the gateway's rule: a file IO property whose value would be
// a credential, by the words the Iceberg FileIO properties use for them.
func holdsASecret(key string) bool {
	k := strings.ToLower(key)
	for _, word := range []string{"secret", "token", "password", "credential", "access-key", "sas", "private-key"} {
		if strings.Contains(k, word) {
			return true
		}
	}
	return false
}

func list(names []string) string {
	if len(names) == 0 {
		return "no connection"
	}
	return strings.Join(names, ", ")
}
