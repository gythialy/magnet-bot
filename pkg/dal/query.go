package dal

import "gorm.io/gorm"

// Query holds the database every DAO reads: hand-written DAOs read db
// directly, and SetDefault rebinds it (package handles stay stateless).
type Query struct {
	db *gorm.DB
}

// Q is the process-wide query handle. Tests swap it through SetDefault and
// restore the previous value on cleanup.
var Q = &Query{}

// Alarm, History and Keyword are the data-access handles for their tables.
// They carry no per-database state: every method reads Q.db, so rebinding the
// database through SetDefault is enough to point them at a new one.
var (
	Alarm   = &alarm{}
	History = &history{}
	Keyword = &keyword{}
)

// SetDefault points every DAO at db. It has no options: the previous
// generated signature accepted gen.DOOption values that no caller ever passed.
func SetDefault(db *gorm.DB) {
	Q.db = db
}

// DB returns the database the DAOs are bound to, or nil before SetDefault.
//
// Callers that need a *gorm.DB for a probe (a Migrator HasTable check) or a
// fixture (an AutoMigrate) used to reach it through a generated DAO's
// UnderlyingDB; DB is that seam, without a model's schema attached to it.
func DB() *gorm.DB {
	return Q.db
}

// Available reports whether SetDefault has bound a database.
func (q *Query) Available() bool { return q.db != nil }
