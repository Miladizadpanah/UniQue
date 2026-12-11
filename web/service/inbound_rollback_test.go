package service

import (
	"errors"
	"testing"
)

// xrayAPIRejection is the whole "revert the save" decision, so it gets its own
// test: a CONFIG rejection reverts the row, a TRANSPORT failure does not.
// Getting this wrong is the difference between "one broken inbound" and "the
// operator's good edit rolled back because the core happened to be restarting".
func TestXrayAPIRejectionClassifiesErrors(t *testing.T) {
	// A configuration the core actually refused: revert.
	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":               {nil, false},
		"build refusal":     {errors.New("failed to build inbound Detur: TLS settings with no certificate"), true},
		"core grpc refusal": {errors.New("rpc error: code = InvalidArgument desc = inbound protocol not supported"), true},
		"api not connected": {errors.New("xray api is not connected"), false},
		"dial refused":      {errors.New("failed to connect to Xray API: dial tcp 127.0.0.1:0: connection refused"), false},
		"grpc unavailable":  {errors.New("rpc error: code = Unavailable desc = connection closed"), false},
	}
	for name, tc := range cases {
		if got := xrayAPIRejection(tc.err); got != tc.want {
			t.Errorf("%s: xrayAPIRejection = %v, want %v", name, got, tc.want)
		}
	}
}
