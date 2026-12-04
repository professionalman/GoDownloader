package aria2

import (
	"errors"
	"testing"
)

func TestCov_UnavailableErrorSummaryOmitsTransportDetail(t *testing.T) {
	e := &UnavailableError{Msg: "aria2 is not reachable", Err: errors.New("dial tcp: connection refused")}
	if e.Summary() != "aria2 is not reachable" {
		t.Fatalf("Summary = %q", e.Summary())
	}
	if e.Error() != "aria2 is not reachable: dial tcp: connection refused" {
		t.Fatalf("Error = %q", e.Error())
	}
}
