package postgres

// Exported for the tests in package postgres_test.
var SplitScript = splitScript

type ScriptPart = scriptPart

const (
	OwnSQL                 = ownSQL
	InstalledExtensionsSQL = installedExtensionsSQL
	ExtensionVersionsSQL   = extensionVersionsSQL
)
