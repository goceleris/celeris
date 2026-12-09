// Package postgres sends the same StartupMessage parameters as v1.5.11 did, and
// reads the session settings it does not set (see below).
//
// # Session settings the driver does not set
//
// The StartupMessage carries the DSN's own parameters and nothing else, the same
// parameters as v1.5.11 sends, so the driver connects through PgBouncer and other
// poolers (a pooler refuses a startup parameter it does not track). The extended protocol
// (every statement with arguments, cached, prepared or unnamed) asks for binary
// results, which do not depend on session settings, except for the columns of a
// type without a codec on the cached and prepared paths (see below). The simple protocol (a
// statement without arguments) reads the server's text, which a role or
// database can change. The driver reads what it can:
//
//   - bytea_output: the text decoder reads the hex form and the escape form.
//   - DateStyle: date, timestamp and timestamptz text is read in the ISO styles
//     (the server reports "ISO, MDY", "ISO, DMY" or "ISO, YMD"). A role or
//     database set to the SQL, Postgres or German style makes a text-format
//     date or timestamp an error that names DateStyle (it was a parse error in
//     v1.5.11); it is never read as another value. Set DateStyle to ISO on the
//     role or database, or give the statement an argument.
//
// # Known limit: extra_float_digits on the simple protocol
//
// extra_float_digits cannot be read back: the server does not report it in
// ParameterStatus. Since PostgreSQL 12 the default (1) prints float4 and
// float8 in the shortest form that reads back exactly. A role or database set
// to 0 or less (ALTER ROLE ... SET extra_float_digits = 0) makes the server
// print 15 (float8) or 6 (float4) significant digits, so a float8 such as
// 0.30000000000000004 reads back as 0.3 on the simple protocol, as it did in
// v1.5.11. Statements with arguments use the binary format and are exact.
// Workaround: set extra_float_digits to 1 or more on the role or database, or
// give the statement an argument. Tracked in goceleris/celeris#1364.
//
// # Types decoded to their text
//
// time, timetz, interval, inet, cidr, macaddr, macaddr8 and oid have a decoder
// for their binary result form, so the driver asks for them in binary on every
// path of the extended protocol (cached, prepared, unnamed, RETURNING, with
// auto_cache_statements off) and decodes them to the text the server prints for
// the value. A *string, and a database/sql string destination, receive that
// text; an *any receives it as a string (oid, a number, as an int64); a *[]byte
// receives the value's wire bytes, as in v1.5.11 and as for every other type
// with a decoder (scan into a string for text). The text equals the server's
// ::text for the value, under the default settings, with two named exceptions:
// inet follows the type's output function, which leaves /32 and /128 off (the
// text(inet) cast keeps them, and so does cidr's), and interval, which follows
// this rule: an interval read with query arguments is in the postgres style
// whatever the session's IntervalStyle; read without arguments it is the
// server's own text, which follows IntervalStyle. For example, under
// IntervalStyle=iso_8601 the interval '1 year 2 mons -3 days 04:05:06.789' reads
// as 1 year 2 mons -3 days +04:05:06.789 with arguments (on every path) and as
// P1Y2M-3DT4H5M6.789S without; under sql_standard as the same postgres form with
// arguments and as +1-2 -3 +4:05:06.789 without. Under the default IntervalStyle
// (postgres) the two are the same string. The binary form carries no style; a
// decoder that follows the session's IntervalStyle on the path with arguments
// too is issue #1622 (v1.6.1). The interval with months, days and
// microseconds all at their largest (smallest) value is infinity (-infinity)
// on PostgreSQL 17 and later and an ordinary finite interval before: the driver reads the server's
// version from the connection's own ParameterStatus (the one [Conn.ServerParam]
// returns, updated by a later report) and prints what that server prints. Behind a
// connection pooler that is the version the pooler reports at connect (PgBouncer
// forwards its server's); a server whose version changes behind a pooler while a
// connection stays open keeps the old reading on that connection, and a report
// with no leading number (a pooler's own string) leaves the reading as it was (a
// connection that never had a parsable report reads as 17). Only the
// all-maximum interval depends on it. None of the eight
// depends on DateStyle or TimeZone. A statement without arguments (the simple
// protocol) returns the server's text, and the driver decodes it to the same Go
// type as on a query with arguments: an *any, a custom sql.Scanner and a
// database/sql any get a string (oid: an int64, read over the whole unsigned
// range; a text that is not an oid is an error) on both paths, as for int4 or
// numeric. A *string gets the text on both; a *[]byte gets the bytes as the
// server sent them, the wire bytes with arguments and the text without. An
// interval follows the IntervalStyle rule above. An interval, time or timetz
// is not decoded to a Go time or duration: scan it into a string, or cast it
// in the query (EXTRACT(EPOCH FROM ...)). Arrays of these types have no decoder and are
// read as the types below.
//
// Through database/sql, macaddr and macaddr8 are text: scan into a string and
// parse it.
//
//	var s string
//	err := row.Scan(&s) // then: hw, err := net.ParseMAC(s)
//
// Scanning into a net.HardwareAddr (or a net.IP, or any named []byte type) fails
// in database/sql's own conversion, with its message: sql: Scan error on column
// index 0, name "macaddr": unsupported Scan, storing driver.Value type string into
// type *net.HardwareAddr. It returned the address in v1.5.x, when the driver
// handed database/sql the binary wire bytes; the driver hands database/sql a
// string now, which is what makes a *string right. A statement without
// arguments gives the same error now (it stored the text's ASCII bytes, not the
// address, before). The native Pool has never
// accepted a *net.HardwareAddr or a *net.IP (unsupported scan dest type), and
// keeps the wire bytes in a *[]byte.
//
// # Types without a codec
//
// The driver has no codec for money, bit, the geometric types, tsvector,
// tsquery, ranges, and the arrays of types without an array codec (numeric[],
// date[], timestamp[], time[], interval[], inet[], oid[] ...) (the list,
// generated from the code, is testdata/text_result_types.json). For a statement
// the driver prepares (the cached path, the default for a statement with arguments, and a
// Prepare), the server is asked for these columns in text, and for every other
// column in binary: the server's own text is the value, in a *string, a
// *[]byte, an *any (a []byte) and a database/sql string destination. That text
// follows the session's settings, as the simple protocol's does: money
// follows lc_monetary, an interval array IntervalStyle, and the date, timestamp
// and timestamptz arrays DateStyle and TimeZone. A v1.5.11 program that decoded
// the binary bytes of one of these columns by hand must read the text now.
//
// The unnamed path (auto_cache_statements=false, and a statement that is not
// cached) sends Parse, Bind and Execute in one flight, so the columns are not
// known when the Bind goes out and everything arrives in binary. There,
// scanning such a column into a *string is an error that names the type and
// says to cast it to text in the query (SELECT col::text), and a *[]byte, *any
// and a sql.Scanner receive the value's wire bytes as in v1.5.11; through
// database/sql the raw bytes reach a *string. Cast to text in the query
// (SELECT col::text) to get the same value on every path. On the simple
// protocol the text is the value.
//
// The formats are fixed when a statement is prepared. A RegisterType made after
// a statement is cached does not change that statement until it is prepared
// again or evicted. After an ALTER TABLE that changes a cached query's result
// type the server answers the next call with SQLSTATE 0A000 (cached plan must
// not change result type); the driver returns that error and drops the cached
// statement, so the call after it prepares the query again. A statement from
// Prepare keeps the server's copy and the error: prepare it again. The one
// exception: when the same query also runs through the cached path on the same
// connection, Prepare and the cached path share one server statement, the cached
// path's 0A000 drops it, and the Prepare handle prepares it again on its next
// call.
//
// A domain over one of these types is read as its base type, so a plain domain
// comes back as text; an array of such a domain has a type of its own and stays
// binary, like the other user-defined types below.
//
// Extension and user-defined types (PostGIS geometry and geography, hstore,
// ltree, composite types, range types you define, enum arrays, pgvector's vector) are left
// as they were in v1.5.11, on every path: they come back in the server's binary
// form. Read them with a library that decodes that form (the PostGIS readers
// do), or cast to text in the query (SELECT col::text). A reader that wants the
// text form, pgvector's Vector.Scan for one, needs the cast. An enum's binary
// form is its text, so an enum needs neither. Typed codecs are tracked in
// goceleris/celeris#1352.
package postgres
