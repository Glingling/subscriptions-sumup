package sumup_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Glingling/subscriptions-sumup"
	"github.com/Glingling/subscriptions-sumup/sumuptest"
)

func TestMajorAndCents(t *testing.T) {
	for cents, want := range map[int64]string{0: "0.00", 5: "0.05", 95: "0.95", 990: "9.90", 123456: "1234.56", -5: "-0.05"} {
		if got := sumup.Major(cents).String(); got != want {
			t.Errorf("%d : %s", cents, got)
		}
	}
	for v, want := range map[float64]int64{9.9: 990, 0.29: 29, 10.1: 1010, 1.15: 115} {
		if got := sumup.Cents(v); got != want {
			t.Errorf("%v : %d", v, got)
		}
	}
}

func TestErrors(t *testing.T) {
	body, status := "", 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer s.Close()
	c := &sumup.Client{Key: "k", Merchant: "M", BaseURL: s.URL}
	for _, x := range []struct {
		status  int
		body    string
		msg     string
		refused bool
	}{
		{400, `[{"error_code":"INVALID","message":"Validation error"}]`, "sumup: 400 INVALID Validation error", true},
		{401, `{"detail":"Unauthorized."}`, "sumup: 401  Unauthorized.", false},
		{402, ``, "sumup: 402", true},
		{409, `{}`, "sumup: 409", false},
		{429, `oops`, "sumup: 429", false},
		{503, `<html>`, "sumup: 503", false},
	} {
		status, body = x.status, x.body
		_, err := c.Checkout(context.Background(), "abc")
		if err == nil || err.Error() != x.msg || sumup.Refused(err) != x.refused {
			t.Errorf("%d : %q %v", x.status, err, sumup.Refused(err))
		}
	}
	if sumup.Refused(errors.New("réseau")) {
		t.Error("une coupure n'est pas un refus")
	}
	if _, err := c.Checkout(context.Background(), "../merchants"); err == nil || sumup.StatusOf(err) != 0 {
		t.Error("identifiant accepté")
	}
}

func TestCreateCheckoutTwiceIsTheSame(t *testing.T) {
	c := sumuptest.New(t).Client()
	n := sumup.NewCheckout{Reference: "r1", Cents: 990, Description: "x"}
	a, err := c.CreateCheckout(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateCheckout(context.Background(), n)
	if err != nil || a.ID != b.ID || b.Cents() != 990 {
		t.Fatalf("%+v %+v %v", a, b, err)
	}
	if m, err := c.MerchantInfo(context.Background()); err != nil || !m.Sandbox {
		t.Fatalf("%+v %v", m, err)
	}
}
