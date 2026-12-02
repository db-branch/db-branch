package domain

import (
	_ "embed"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	// SampleBaseName is the default name of the built-in sample base.
	SampleBaseName = "shop"
	// SampleBaseDescription describes what the built-in sample base holds.
	SampleBaseDescription = "Sample shop database (customers, products, orders, order_items)"
	// DefaultSampleMySQLSeries is the default MySQL series for sample bases so
	// created branches can immediately try upgrading to 8.4.
	DefaultSampleMySQLSeries = "8.0"
	// DefaultSampleMariaDBSeries is the default MariaDB series for sample bases
	// so created branches can immediately try upgrading to 11.8 or 12.3.
	DefaultSampleMariaDBSeries = "11.4"
	// DefaultSamplePostgresSeries is the default PostgreSQL series for sample bases
	// so created branches can immediately try upgrading to 19.
	DefaultSamplePostgresSeries = "18"
)

//go:embed sample/mysql_shop.sql
var sampleMySQL string

//go:embed sample/mariadb_shop.sql
var sampleMariaDB string

//go:embed sample/postgres_shop.sql
var samplePostgres string

// SampleSQL returns the built-in synthetic shop dump for engine.
func SampleSQL(engine Engine) (string, bool) {
	switch engine {
	case MySQL:
		return sampleMySQL, true
	case MariaDB:
		return sampleMariaDB, true
	case Postgres:
		return samplePostgres, true
	default:
		return "", false
	}
}

// SampleRuntimeSuitable reports whether ref can load the built-in sample SQL.
func SampleRuntimeSuitable(ref RuntimeRef) bool {
	switch ref.Engine {
	case MySQL:
		return !strings.HasPrefix(ref.Version, "5.")
	case MariaDB, Postgres:
		return true
	default:
		return false
	}
}

// SampleDefaultSeries returns the default runtime series for sample bases of engine.
func SampleDefaultSeries(engine Engine) (string, bool) {
	switch engine {
	case MySQL:
		return DefaultSampleMySQLSeries, true
	case MariaDB:
		return DefaultSampleMariaDBSeries, true
	case Postgres:
		return DefaultSamplePostgresSeries, true
	default:
		return "", false
	}
}

// RuntimeSeries returns the upgrade series identifier of ref (e.g. "8.0" for
// MySQL 8.0.46, "18" for PostgreSQL 18.7), or "" for unknown engines.
func RuntimeSeries(ref RuntimeRef) string {
	switch ref.Engine {
	case MySQL, MariaDB:
		return MySQLSeries(ref.Version)
	case Postgres:
		m := pgMajor(parseVersion(ref.Version))
		if m.major >= 10 {
			return strconv.Itoa(m.major)
		}
		return fmt.Sprintf("%d.%d", m.major, m.minor)
	default:
		return ""
	}
}

// ValidateSampleRuntime checks whether ref is valid for creating a sample base
// of eng (matching engine and passing SampleRuntimeSuitable).
func ValidateSampleRuntime(eng Engine, ref RuntimeRef) error {
	if ref.Engine != eng {
		return fmt.Errorf("%w: runtime %s does not match engine %s", ErrInvalidRuntime, ref, eng)
	}
	if !SampleRuntimeSuitable(ref) {
		return fmt.Errorf("%w: runtime %s is not suitable for the sample base", ErrInvalidRuntime, ref)
	}
	return nil
}

// ResolveSampleRuntime picks the runtime for a sample base from installed and
// catalog-available runtimes. When explicit is non-nil it validates and uses
// that exact runtime; otherwise it prefers an already-installed suitable
// runtime in the engine's default series (MySQL 8.0 / PostgreSQL 18), then the
// newest patch of that series from the catalog, falling back to any other
// suitable runtime only if the default series is absent everywhere.
func ResolveSampleRuntime(eng Engine, explicit *RuntimeRef, installed, available []RuntimeRef) (ref RuntimeRef, needInstall bool, err error) {
	if explicit != nil {
		exp := *explicit
		if err := ValidateSampleRuntime(eng, exp); err != nil {
			return RuntimeRef{}, false, err
		}
		if slices.Contains(installed, exp) {
			return exp, false, nil
		}
		if slices.Contains(available, exp) {
			return exp, true, nil
		}
		return RuntimeRef{}, false, fmt.Errorf("%s: %w", exp, ErrRuntimeNotFound)
	}

	if defSeries, ok := SampleDefaultSeries(eng); ok {
		if r, ok := newestSampleMatch(installed, eng, defSeries); ok {
			return r, false, nil
		}
		if r, ok := newestSampleMatch(available, eng, defSeries); ok {
			return r, true, nil
		}
	}
	if r, ok := newestSampleMatch(installed, eng, ""); ok {
		return r, false, nil
	}
	if r, ok := newestSampleMatch(available, eng, ""); ok {
		return r, true, nil
	}
	return RuntimeRef{}, false, fmt.Errorf("%s: %w", eng, ErrRuntimeNotFound)
}

func newestSampleMatch(refs []RuntimeRef, eng Engine, series string) (RuntimeRef, bool) {
	var best RuntimeRef
	found := false
	for _, r := range refs {
		if r.Engine != eng || !SampleRuntimeSuitable(r) {
			continue
		}
		if series != "" && RuntimeSeries(r) != series {
			continue
		}
		if !found || compareVersions(best.Version, r.Version) < 0 {
			best = r
			found = true
		}
	}
	return best, found
}
