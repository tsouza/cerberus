package testsql

import "testing"

func TestDescribeResult(t *testing.T) {
	t.Parallel()
	const query = "SELECT MetricName, Attributes FROM t WHERE x = ?"
	const want = "DESCRIBE TABLE (SELECT MetricName, Attributes FROM t WHERE x = ?)"
	if got := DescribeResult(query); got != want {
		t.Errorf("DescribeResult(%q) = %q, want %q", query, got, want)
	}
}
