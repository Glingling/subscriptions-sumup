// Package sumuptest est un faux SumUp pour les tests : il garde des checkouts
// et des cartes en mémoire, et sait refuser, tomber en panne ou perdre une
// réponse après avoir encaissé.
package sumuptest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Glingling/subscriptions-sumup"
)

type checkout struct {
	id, reference, currency, customer, status, purpose, token string
	amount                                                    float64
}

// Server est le faux SumUp. Ses réglages se changent par Set.
type Server struct {
	mu        sync.Mutex
	url       string
	t         testing.TB
	n         int
	checkouts map[string]*checkout
	cards     map[string][]string // client → jetons actifs
	mode      Mode
	payments  int
}

// Mode règle le comportement des appels suivants.
type Mode struct {
	Down       int  // code HTTP rendu à tout appel
	Decline    bool // la carte est refusée : le checkout passe FAILED
	Reject     int  // code rendu au débit, le checkout restant PENDING
	LoseAnswer bool // encaisse, mais coupe la connexion avant de répondre
	NeedsPayer bool // la banque exige le client (3-D Secure)
	Processing bool // la banque ne répond pas encore : PENDING
	NoCheckout int  // code rendu à toute création de checkout
	LoseCard   bool // le client remplit le formulaire, mais aucune carte n'est gardée
}

const (
	Key      = "sup_sk_test"
	Merchant = "MTEST"
)

func New(t testing.TB) *Server {
	s := &Server{t: t, checkouts: map[string]*checkout{}, cards: map[string][]string{}}
	h := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(h.Close)
	s.url = h.URL
	return s
}

func (s *Server) Client() *sumup.Client {
	return &sumup.Client{Key: Key, Merchant: Merchant, BaseURL: s.url}
}

func (s *Server) Set(m Mode) { s.mu.Lock(); defer s.mu.Unlock(); s.mode = m }

// Payments compte les encaissements : la carte d'un client débitée pour de vrai.
func (s *Server) Payments() int { s.mu.Lock(); defer s.mu.Unlock(); return s.payments }

// Checkouts compte les checkouts créés.
func (s *Server) Checkouts() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.checkouts) }

// Cards rend les jetons actifs d'un client.
func (s *Server) Cards(customer string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cards[customer]...)
}

// Status rend l'état d'un checkout.
func (s *Server) Status(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.checkouts[id]; c != nil {
		return c.status
	}
	return ""
}

// Forget fait disparaître un checkout : SumUp répond 404.
func (s *Server) Forget(id string) { s.mu.Lock(); defer s.mu.Unlock(); delete(s.checkouts, id) }

// Fill remplit le formulaire d'un checkout, comme le ferait le client : il paie,
// ou enregistre une nouvelle carte.
func (s *Server) Fill(id string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.checkouts[id]
	if c == nil || c.status != sumup.Pending {
		s.t.Fatalf("sumuptest: checkout %q non payable", id)
	}
	c.status = sumup.Paid
	if c.purpose == sumup.PurposeSetup {
		if s.mode.LoseCard {
			return
		}
		s.n++
		c.token = fmt.Sprintf("card-%d", s.n)
		s.cards[c.customer] = append(s.cards[c.customer], c.token)
	} else {
		s.payments++
	}
}

// SaveCard garde après coup la carte d'un formulaire rempli avec LoseCard, comme
// le ferait SumUp avec du retard.
func (s *Server) SaveCard(id string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.checkouts[id]
	if c == nil || c.status != sumup.Paid || c.purpose != sumup.PurposeSetup || c.token != "" {
		s.t.Fatalf("sumuptest: pas de carte en retard pour %q", id)
	}
	s.n++
	c.token = fmt.Sprintf("card-%d", s.n)
	s.cards[c.customer] = append(s.cards[c.customer], c.token)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error_code": code, "message": code})
	}
	if s.mode.Down != 0 {
		fail(s.mode.Down, "DOWN")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+Key {
		fail(http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	var in struct {
		Reference string  `json:"checkout_reference"`
		Amount    float64 `json:"amount"`
		Currency  string  `json:"currency"`
		Merchant  string  `json:"merchant_code"`
		Customer  string  `json:"customer_id"`
		Purpose   string  `json:"purpose"`
		Token     string  `json:"token"`
		OnFile    struct {
			Initiator string `json:"initiator"`
			Usage     string `json:"usage"`
		} `json:"credentials_on_file"`
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(http.StatusBadRequest, "INVALID")
			return
		}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/merchants/"+Merchant:
		_ = json.NewEncoder(w).Encode(map[string]any{"merchant_code": Merchant, "default_currency": "EUR", "sandbox": true})
	case r.Method == http.MethodPost && r.URL.Path == "/v0.1/customers":
		if _, ok := s.cards[in.Customer]; ok {
			fail(http.StatusConflict, "CUSTOMER_ALREADY_EXISTS")
			return
		}
		s.cards[in.Customer] = nil
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && len(parts) == 4 && parts[3] == "payment-instruments":
		list := []map[string]any{}
		for i, t := range s.cards[parts[2]] {
			list = append(list, map[string]any{"token": t, "active": true, "created_at": fmt.Sprintf("2026-01-01T00:00:%02dZ", i),
				"card": map[string]string{"last_4_digits": "4242", "type": "VISA"}})
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodDelete && len(parts) == 5 && parts[3] == "payment-instruments":
		kept := []string{}
		for _, t := range s.cards[parts[2]] {
			if t != parts[4] {
				kept = append(kept, t)
			}
		}
		s.cards[parts[2]] = kept
	case r.Method == http.MethodPost && r.URL.Path == "/v0.1/checkouts":
		if s.mode.NoCheckout != 0 {
			fail(s.mode.NoCheckout, "REJECTED")
			return
		}
		if in.Merchant != Merchant || in.Reference == "" || len(in.Reference) > 64 {
			fail(http.StatusBadRequest, "INVALID")
			return
		}
		for _, c := range s.checkouts {
			if c.reference == in.Reference {
				fail(http.StatusConflict, "DUPLICATED_CHECKOUT")
				return
			}
		}
		s.n++
		c := &checkout{id: fmt.Sprintf("checkout-%d", s.n), reference: in.Reference, amount: in.Amount,
			currency: in.Currency, customer: in.Customer, purpose: in.Purpose, status: sumup.Pending}
		s.checkouts[c.id] = c
		w.WriteHeader(http.StatusCreated)
		s.write(w, c)
	case r.Method == http.MethodGet && r.URL.Path == "/v0.1/checkouts":
		for _, c := range s.checkouts {
			if c.reference == r.URL.Query().Get("checkout_reference") {
				_, _ = w.Write([]byte("["))
				s.write(w, c)
				_, _ = w.Write([]byte("]"))
				return
			}
		}
		fail(http.StatusNotFound, "NOT_FOUND")
	case len(parts) == 3 && parts[1] == "checkouts":
		c := s.checkouts[parts[2]]
		if c == nil {
			fail(http.StatusNotFound, "NOT_FOUND")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.write(w, c)
		case http.MethodDelete:
			if c.status == sumup.Paid || c.status == sumup.Expired {
				fail(http.StatusConflict, "CHECKOUT_PROCESSED")
				return
			}
			c.status = sumup.Expired
			s.write(w, c)
		case http.MethodPut:
			s.charge(w, c, in.Customer, in.Token, in.OnFile.Initiator, fail)
		}
	default:
		fail(http.StatusNotFound, "NOT_FOUND")
	}
}

func (s *Server) charge(w http.ResponseWriter, c *checkout, customer, token, initiator string, fail func(int, string)) {
	if initiator == "" {
		s.t.Errorf("sumuptest: débit sans credentials_on_file")
	}
	known := false
	for _, t := range s.cards[customer] {
		known = known || t == token
	}
	switch {
	case c.status != sumup.Pending && c.status != sumup.Failed:
		fail(http.StatusConflict, "CHECKOUT_PROCESSED")
	case !known:
		fail(http.StatusNotFound, "NOT_FOUND")
	case s.mode.Reject != 0:
		fail(s.mode.Reject, "REJECTED")
	case s.mode.Decline:
		c.status = sumup.Failed
		s.write(w, c)
	case s.mode.NeedsPayer:
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"next_step":{"url":"https://bank.example/3ds","method":"POST"}}`))
	case s.mode.Processing:
		s.write(w, c)
	default:
		c.status = sumup.Paid
		s.payments++
		if s.mode.LoseAnswer {
			panic(http.ErrAbortHandler)
		}
		s.write(w, c)
	}
}

func (s *Server) write(w http.ResponseWriter, c *checkout) {
	out := map[string]any{"id": c.id, "checkout_reference": c.reference, "amount": c.amount, "currency": c.currency,
		"merchant_code": Merchant, "customer_id": c.customer, "status": c.status, "purpose": c.purpose,
		"hosted_checkout_url": "https://checkout.sumup.com/pay/" + c.id}
	if c.token != "" {
		out["payment_instrument"] = map[string]string{"token": c.token}
	}
	if c.status == sumup.Paid {
		out["transactions"] = []map[string]any{{"id": "tx-" + c.id, "transaction_code": "T" + c.id, "status": "SUCCESSFUL",
			"amount": c.amount, "currency": c.currency}}
	}
	_ = json.NewEncoder(w).Encode(out)
}
