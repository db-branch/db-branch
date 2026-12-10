package domain

import (
	"net"
	"net/url"
	"strconv"
)

// DefaultRuntimes is the registry the process works with. It starts with the
// built-in engines (MySQL, PostgreSQL); further engines must be registered
// before anything is decoded (stored state names runtimes, and
// RuntimeRef.UnmarshalText refuses an engine it does not know).
var DefaultRuntimes = NewBuiltinRuntimes()

// NewBuiltinRuntimes returns a new registry holding the built-in engines (MySQL, MariaDB, PostgreSQL).
func NewBuiltinRuntimes() *RuntimeRegistry {
	r := NewRuntimeRegistry()
	for _, s := range []EngineSpec{mysqlSpec(), mariadbSpec(), postgresSpec()} {
		if err := r.Register(s); err != nil {
			panic(err) // the built-in declarations are fixed: a mistake shows in every test
		}
	}
	return r
}

// MySQL and MariaDB match the 16K InnoDB page inherited from <pool>/db-branch;
// PostgreSQL uses an 8K page so it overrides recordsize to 8K.
func builtinZFSProps() map[string]string {
	return map[string]string{"recordsize": "16K", "compression": "lz4"}
}

func postgresZFSProps() map[string]string {
	return map[string]string{"recordsize": "8K", "compression": "lz4"}
}

func mysqlSpec() EngineSpec {
	return EngineSpec{
		Engine:           MySQL,
		DisplayName:      "MySQL",
		MemoryOverheadMB: DefaultMySQLOverheadMB,
		ZFSProps:         builtinZFSProps(),
		Protocols:   []ProtocolPort{{Name: "mysql", Primary: true}},
		Capabilities: RuntimeCaps{
			Query: true, Checkpoints: true, LiveFreeze: false, Upgrade: true,
			SourceDump: true, BranchMerge: true, HistoryRecord: true,
			UpdateStats: true,
		},
		CheckUpgradePath: checkMySQLPath,
	}
}

func mariadbSpec() EngineSpec {
	return EngineSpec{
		Engine:           MariaDB,
		DisplayName:      "MariaDB",
		MemoryOverheadMB: DefaultMariaDBOverheadMB,
		ZFSProps:         builtinZFSProps(),
		Protocols:   []ProtocolPort{{Name: "mysql", Primary: true}},
		Capabilities: RuntimeCaps{
			Query: true, Checkpoints: true, LiveFreeze: false, Upgrade: true,
			SourceDump: true, BranchMerge: false, HistoryRecord: false,
			UpdateStats: true,
		},
		CheckUpgradePath: checkMariaDBPath,
	}
}

func postgresSpec() EngineSpec {
	return EngineSpec{
		Engine:           Postgres,
		DisplayName:      "PostgreSQL",
		CollationBound:   true,
		MemoryOverheadMB: DefaultPostgresOverheadMB,
		ZFSProps:         postgresZFSProps(),
		Protocols:      []ProtocolPort{{Name: "postgres", Primary: true}},
		Capabilities: RuntimeCaps{
			Query: true, Checkpoints: true, Upgrade: true,
			SourceDump: true, BranchMerge: true, UpdateStats: true,
		},
		CheckUpgradePath: checkPostgresPath,
		// PostgreSQL clients land in the maintenance database "postgres".
		FormatDSN: func(host string, port int, user, password string) string {
			return formatDSN(Postgres, host, port, user, password, "/postgres")
		},
	}
}

func formatDSN(e Engine, host string, port int, user, password, path string) string {
	u := url.URL{
		Scheme: string(e),
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		Path:   path,
	}
	return u.String()
}
