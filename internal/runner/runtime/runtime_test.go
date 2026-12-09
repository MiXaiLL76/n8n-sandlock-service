package runtime

import (
	"testing"
)

func TestBlockEgress(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts *CreateOptions
		want bool
	}{
		{name: "nil", opts: nil, want: false},
		{name: "empty", opts: &CreateOptions{}, want: false},
		{name: "public", opts: &CreateOptions{Egress: EgressPublic}, want: false},
		{name: "none", opts: &CreateOptions{Egress: EgressNone}, want: true},
	} {
		if got := tc.opts.BlockEgress(); got != tc.want {
			t.Errorf("%s: BlockEgress() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A value ParseEgress would have refused cannot be read as a policy.
func TestBlockEgressPanicsOnUnvalidatedValue(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("BlockEgress() did not panic")
		}
	}()
	(&CreateOptions{Egress: "allow-all"}).BlockEgress()
}

// Validate sets the default egress and refuses a value it does not know.
func TestValidateEgress(t *testing.T) {
	for _, tc := range []struct {
		egress  Egress
		want    Egress
		wantErr bool
	}{
		{egress: "", want: EgressPublic},
		{egress: EgressPublic, want: EgressPublic},
		{egress: EgressNone, want: EgressNone},
		{egress: "allow-all", wantErr: true},
	} {
		options := CreateOptions{Egress: tc.egress}
		err := options.Validate()
		if (err != nil) != tc.wantErr {
			t.Errorf("Validate() with egress %q: error = %v, want an error: %v", tc.egress, err, tc.wantErr)
		}
		if err == nil && options.Egress != tc.want {
			t.Errorf("Validate() with egress %q set %q, want %q", tc.egress, options.Egress, tc.want)
		}
	}
}
