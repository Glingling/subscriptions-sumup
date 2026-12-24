// Package sumup est un petit client de l'API SumUp : enregistrer une carte
// (saisie dans le formulaire de SumUp, jamais ici), la débiter, rembourser.
//
// Les montants sont toujours en centimes. Une erreur *Error est une réponse de
// SumUp ; toute autre erreur (réseau, délai) laisse l'issue inconnue : il faut
// relire le checkout avant de conclure.
//
// https://developer.sumup.com/api
package sumup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const DefaultBaseURL = "https://api.sumup.com"

// États d'un checkout.
const (
	Pending = "PENDING"
	Paid    = "PAID"
	Failed  = "FAILED"
	Expired = "EXPIRED"
)

// PurposeSetup : le checkout enregistre une carte.
const PurposeSetup = "SETUP_RECURRING_PAYMENT"

// Client parle à l'API avec une clé secrète. Utilisable par plusieurs goroutines.
type Client struct {
	Key      string
	Merchant string       // code marchand
	BaseURL  string       // vide : DefaultBaseURL
	HTTP     *http.Client // nil : un client avec un délai de 30 s
}

var defaultHTTP = &http.Client{Timeout: 30 * time.Second}

// Configured dit si la clé et le marchand sont renseignés.
func (c *Client) Configured() bool { return c != nil && c.Key != "" && c.Merchant != "" }

// Error est une réponse d'erreur de SumUp.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	return strings.TrimSpace(fmt.Sprintf("sumup: %d %s %s", e.Status, e.Code, e.Message))
}

// StatusOf rend le code HTTP d'une erreur de SumUp, 0 si SumUp n'a pas répondu.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func NotFound(err error) bool { return StatusOf(err) == http.StatusNotFound }

// Conflict : existe déjà, ou déjà traité.
func Conflict(err error) bool { return StatusOf(err) == http.StatusConflict }

// Refused : SumUp a refusé cette demande pour de bon. Une clé invalide, trop de
// requêtes ou une panne ne disent rien de la carte ; 409 veut dire déjà traité.
func Refused(err error) bool {
	switch s := StatusOf(err); s {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout,
		http.StatusConflict, http.StatusTooManyRequests:
		return false
	default:
		return s >= 400 && s < 500
	}
}

var idRe = regexp.MustCompile(`\A[A-Za-z0-9_-]{1,100}\z`)

// ValidID vérifie un identifiant avant qu'il n'entre dans une adresse.
func ValidID(s string) bool { return idRe.MatchString(s) }

func checkIDs(ids ...string) error {
	for _, id := range ids {
		if !ValidID(id) {
			return errors.New("sumup: identifiant invalide")
		}
	}
	return nil
}

// Major écrit des centimes en unités, sans passer par un flottant : 95 → 0.95.
func Major(cents int64) json.Number {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return json.Number(fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100))
}

// Cents lit un montant rendu par SumUp.
func Cents(major float64) int64 { return int64(math.Round(major * 100)) }

type Transaction struct {
	ID       string  `json:"id"`
	Code     string  `json:"transaction_code"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
	Status   string  `json:"status"` // SUCCESSFUL, CANCELLED, FAILED, PENDING, REFUNDED
}

type Checkout struct {
	ID              string  `json:"id"`
	Reference       string  `json:"checkout_reference"`
	Merchant        string  `json:"merchant_code"`
	Amount          float64 `json:"amount"`
	Currency        string  `json:"currency"`
	Status          string  `json:"status"`
	Customer        string  `json:"customer_id"`
	Purpose         string  `json:"purpose"`
	HostedURL       string  `json:"hosted_checkout_url"`
	TransactionID   string  `json:"transaction_id"`
	TransactionCode string  `json:"transaction_code"`
	Instrument      struct {
		Token string `json:"token"`
	} `json:"payment_instrument"`
	Transactions []Transaction `json:"transactions"`
}

func (c *Checkout) Cents() int64 { return Cents(c.Amount) }

// Processing : la banque n'a pas encore répondu à un débit.
func (c *Checkout) Processing() bool {
	for _, t := range c.Transactions {
		if t.Status == "PENDING" {
			return true
		}
	}
	return false
}

// Successful rend l'identifiant et le code de la transaction réussie.
func (c *Checkout) Successful() (id, code string) {
	id, code = c.TransactionID, c.TransactionCode
	for _, t := range c.Transactions {
		if t.Status == "SUCCESSFUL" {
			if id == "" {
				id = t.ID
			}
			if code == "" {
				code = t.Code
			}
		}
	}
	return id, code
}

// NewCheckout décrit un checkout à créer. Reference est unique chez SumUp
// (64 caractères au plus) : c'est elle qui rend la création rejouable.
type NewCheckout struct {
	Reference   string
	Cents       int64
	Currency    string // vide : EUR
	Description string
	Customer    string
	Setup       bool   // enregistre une carte
	Hosted      bool   // page de paiement hébergée par SumUp
	ReturnURL   string // webhook
	RedirectURL string
	ValidUntil  time.Time
}

// CreateCheckout crée un checkout, ou rend celui qui porte déjà cette référence.
func (c *Client) CreateCheckout(ctx context.Context, n NewCheckout) (*Checkout, error) {
	if n.Currency == "" {
		n.Currency = "EUR"
	}
	body := map[string]any{
		"checkout_reference": n.Reference,
		"amount":             Major(n.Cents),
		"currency":           n.Currency,
		"merchant_code":      c.Merchant,
		"description":        n.Description,
	}
	for k, v := range map[string]string{"customer_id": n.Customer, "return_url": n.ReturnURL, "redirect_url": n.RedirectURL} {
		if v != "" {
			body[k] = v
		}
	}
	if n.Setup {
		body["purpose"] = PurposeSetup
	}
	if n.Hosted {
		body["hosted_checkout"] = map[string]bool{"enabled": true}
	}
	if !n.ValidUntil.IsZero() {
		body["valid_until"] = n.ValidUntil.UTC().Format(time.RFC3339)
	}
	var out Checkout
	err := c.do(ctx, http.MethodPost, "/v0.1/checkouts", body, &out)
	if Conflict(err) {
		found, ferr := c.FindCheckout(ctx, n.Reference)
		if ferr != nil {
			return nil, ferr
		}
		if found != nil {
			return found, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return &out, checkIDs(out.ID)
}

func (c *Client) Checkout(ctx context.Context, id string) (*Checkout, error) {
	if err := checkIDs(id); err != nil {
		return nil, err
	}
	var out Checkout
	if err := c.do(ctx, http.MethodGet, "/v0.1/checkouts/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FindCheckout rend nil si aucun checkout ne porte cette référence.
func (c *Client) FindCheckout(ctx context.Context, reference string) (*Checkout, error) {
	var list []Checkout
	err := c.do(ctx, http.MethodGet, "/v0.1/checkouts?checkout_reference="+url.QueryEscape(reference), nil, &list)
	if err != nil && !NotFound(err) {
		return nil, err
	}
	for i := range list {
		if list[i].Reference == reference {
			return &list[i], nil
		}
	}
	return nil, nil
}

// Close empêche définitivement d'encaisser un checkout. nil ne veut pas dire
// « non payé » : il a pu l'être juste avant, il faut le relire.
func (c *Client) Close(ctx context.Context, id string) error {
	if err := checkIDs(id); err != nil {
		return err
	}
	err := c.do(ctx, http.MethodDelete, "/v0.1/checkouts/"+id, nil, nil)
	if Conflict(err) || NotFound(err) {
		return nil
	}
	return err
}

// NextStep : la banque demande une action du client (3-D Secure).
type NextStep struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Payload map[string]string `json:"payload"`
}

// Charge débite une carte enregistrée. present : le client est devant l'écran
// et peut répondre à sa banque ; sinon c'est une échéance d'abonnement. Une
// réponse ne vaut pas confirmation : relire le checkout.
func (c *Client) Charge(ctx context.Context, checkout, customer, token string, present bool) (*NextStep, error) {
	if err := checkIDs(checkout, customer, token); err != nil {
		return nil, err
	}
	by := map[string]string{"initiator": "merchant", "usage": "recurring"}
	if present {
		by = map[string]string{"initiator": "customer"}
	}
	var out struct {
		Next *NextStep `json:"next_step"`
	}
	err := c.do(ctx, http.MethodPut, "/v0.1/checkouts/"+checkout, map[string]any{
		"payment_type": "card", "token": token, "customer_id": customer, "credentials_on_file": by}, &out)
	return out.Next, err
}

// EnsureCustomer déclare un client ; email peut être vide.
func (c *Client) EnsureCustomer(ctx context.Context, id, email string) error {
	if err := checkIDs(id); err != nil {
		return err
	}
	body := map[string]any{"customer_id": id}
	if email != "" {
		body["personal_details"] = map[string]string{"email": email}
	}
	err := c.do(ctx, http.MethodPost, "/v0.1/customers", body, nil)
	if Conflict(err) {
		return nil
	}
	return err
}

// Card est une carte enregistrée. Le jeton ne sert qu'avec notre clé.
type Card struct {
	Token   string
	Active  bool
	Last4   string
	Type    string
	Created string
}

func (c *Client) Cards(ctx context.Context, customer string) ([]Card, error) {
	if err := checkIDs(customer); err != nil {
		return nil, err
	}
	var list []struct {
		Token  string `json:"token"`
		Active *bool  `json:"active"`
		Card   struct {
			Last4 string `json:"last_4_digits"`
			Type  string `json:"type"`
		} `json:"card"`
		Created string `json:"created_at"`
	}
	if err := c.do(ctx, http.MethodGet, "/v0.1/customers/"+customer+"/payment-instruments", nil, &list); err != nil {
		return nil, err
	}
	out := make([]Card, 0, len(list))
	for _, x := range list {
		out = append(out, Card{x.Token, x.Active == nil || *x.Active, x.Card.Last4, x.Card.Type, x.Created})
	}
	return out, nil
}

// ForgetCard rend un jeton inutilisable.
func (c *Client) ForgetCard(ctx context.Context, customer, token string) error {
	if err := checkIDs(customer, token); err != nil {
		return err
	}
	err := c.do(ctx, http.MethodDelete, "/v0.1/customers/"+customer+"/payment-instruments/"+token, nil, nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// Merchant est le compte marchand : de quoi vérifier la clé au démarrage.
type Merchant struct {
	Code     string `json:"merchant_code"`
	Currency string `json:"default_currency"`
	Sandbox  bool   `json:"sandbox"`
}

func (c *Client) MerchantInfo(ctx context.Context) (*Merchant, error) {
	if err := checkIDs(c.Merchant); err != nil {
		return nil, err
	}
	var out Merchant
	if err := c.do(ctx, http.MethodGet, "/v1/merchants/"+c.Merchant, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	h := c.HTTP
	if h == nil {
		h = defaultHTTP
	}
	res, err := h.Do(req)
	if err != nil {
		return fmt.Errorf("sumup: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("sumup: %w", err)
	}
	if res.StatusCode/100 != 2 {
		return parseError(res.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("sumup: réponse illisible: %w", err)
	}
	return nil
}

// parseError lit les formes d'erreur de SumUp : un objet, ou une liste d'objets.
func parseError(status int, raw []byte) error {
	type body struct {
		Code    string `json:"error_code"`
		Message string `json:"message"`
		Other   string `json:"error_message"`
		Detail  string `json:"detail"`
	}
	var one body
	if json.Unmarshal(raw, &one) != nil {
		var many []body
		if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
			one = many[0]
		}
	}
	e := &Error{Status: status, Code: one.Code, Message: one.Message}
	for _, m := range []string{one.Other, one.Detail} {
		if e.Message == "" {
			e.Message = m
		}
	}
	return e
}

// Refund rembourse une transaction, en tout ou partie.
func (c *Client) Refund(ctx context.Context, transaction string, cents int64) error {
	if err := checkIDs(c.Merchant, transaction); err != nil {
		return err
	}
	if cents <= 0 {
		return errors.New("sumup: montant à rembourser invalide")
	}
	return c.do(ctx, http.MethodPost, "/v1.0/merchants/"+c.Merchant+"/payments/"+transaction+"/refunds", map[string]any{"amount": cents}, nil)
}

// Refunded rend ce qui a déjà été remboursé d'une transaction, en centimes.
func (c *Client) Refunded(ctx context.Context, transaction string) (int64, error) {
	if err := checkIDs(c.Merchant, transaction); err != nil {
		return 0, err
	}
	var out struct {
		Events []struct {
			Type   string  `json:"type"`
			Status string  `json:"status"`
			Amount float64 `json:"amount"`
		} `json:"events"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2.1/merchants/"+c.Merchant+"/transactions?id="+url.QueryEscape(transaction), nil, &out); err != nil {
		return 0, err
	}
	var sum int64
	for _, e := range out.Events {
		if e.Type == "REFUND" && e.Status != "FAILED" {
			sum += Cents(math.Abs(e.Amount))
		}
	}
	return sum, nil
}
