package testsql

// DescribeResult wraps query in a `DESCRIBE TABLE (...)` statement, which
// reports the name and ClickHouse type of each column query projects without
// reading its rows. A test substrate whose driver cannot carry a column's native
// type — chDB's Parquet transport, which receives Map columns only after
// [RewriteMapProjections] stringified them — reads the types the native
// protocol would carry from it.
func DescribeResult(query string) string {
	return "DESCRIBE TABLE (" + query + ")"
}
