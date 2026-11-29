package domain

import (
	_ "embed"
	"strings"
)

const (
	// SampleBaseName is the default name of the built-in sample base.
	SampleBaseName = "shop"
	// SampleBaseDescription describes what the built-in sample base holds.
	SampleBaseDescription = "Sample shop database (customers, products, orders, order_items)"
	// DefaultSampleMySQLVersion is the preferred MySQL runtime for sample bases.
	DefaultSampleMySQLVersion = "8.4.13"
)

//go:embed sample/mysql_shop.sql
var sampleMySQL string

//go:embed sample/postgres_shop.sql
var samplePostgres string

// SampleSQL returns the built-in synthetic shop dump for engine.
func SampleSQL(engine Engine) (string, bool) {
	switch engine {
	case MySQL:
		return sampleMySQL, true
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
	case Postgres:
		return true
	default:
		return false
	}
}
