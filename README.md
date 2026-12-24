# subscriptions-sumup

Client SumUp et moteur d'abonnements en Go, sur GORM (Postgres ou SQLite).

Projet indépendant, non affilié à SumUp. SumUp est une marque de son propriétaire.

```bash
go get github.com/Glingling/subscriptions-sumup
```

| Paquet | Rôle |
| --- | --- |
| `sumup` | client de l'API : cartes, débits, remboursements, montants en centimes |
| `subscription` | échéances, nouveaux essais, changement de carte, résiliation, webhook |
| `sumuptest` | faux SumUp pour les tests : refus, pannes, réponses perdues |

SumUp ne connaît pas les abonnements : il garde la carte, et ce module la débite.
Prix, factures, e-mails et droits d'accès restent dans l'app.

## Utilisation

```go
engine, err := subscription.New(db, &sumup.Client{Key: key, Merchant: merchant}, subscription.Config{
	App:         "monapp",
	ReturnURL:   "https://api.monapp.fr/sumup",
	RedirectURL: "https://monapp.fr/compte",
	Hooks: subscription.Hooks{
		// Dans la transaction du paiement : tout passe, ou rien.
		Paid: func(tx *gorm.DB, sub *subscription.Subscription, p *subscription.Payment) error {
			return emettreFacture(tx, sub.Owner, p)
		},
		// Après l'enregistrement : e-mails, cache.
		Event: func(ctx context.Context, e subscription.Event) { prevenir(ctx, e) },
	},
})
subscription.Migrate(db)              // ou subscription/schema.sql
go engine.Run(ctx, time.Minute)       // échéances et reprises
mux.Handle("POST /sumup", engine.Webhook())

form, err := engine.Subscribe(ctx, compte, email, subscription.Offer{
	Plan: "pro", Description: "Abonnement Pro", AmountCents: 990, Months: 1,
})
// form.CheckoutID va au widget SumUp ; au retour du client :
status, err := engine.Confirm(ctx, compte, form.PaymentID)

sub, err := engine.Get(ctx, compte)
if sub.Open(time.Now(), 24*time.Hour) { /* accès payé */ }
```

Aussi : `ChangeCard`, `Cancel`, `Resume`, `SetOffer`, `Charge` (débit ponctuel de la
carte), `OpenPayment` (paiement ponctuel par formulaire), `Close` (suppression d'un
compte). `Hooks.Quote` calcule le montant de chaque échéance si le prix varie.

## Garanties

- Un paiement est noté en base avant d'être demandé, et passe par un seul checkout,
  encaissable une seule fois. Une coupure se reprend sans risque de double débit.
- L'état est toujours relu chez SumUp. Le webhook n'est pas signé : il sert de signal.
- Une panne, une clé révoquée ou une limite de requêtes n'est jamais un refus de carte,
  quelle que soit sa durée.
- Un refus ferme le checkout chez SumUp avant l'essai suivant.
- Aucun paiement ne reste bloqué sans fin : un checkout refusé à la création, ou disparu
  chez SumUp depuis un jour, compte comme un refus.
- `ErrCardNotSaved` rendu par `Confirm` est définitif : une carte gardée en retard par SumUp
  n'est ni utilisée ni débitée.
- Une nouvelle carte est essayée aussitôt, sans repousser la fin prévue si elle est refusée.
- Un paiement et ses effets dans l'app s'appliquent une seule fois, ensemble.
- Une opération à la fois par client, même entre plusieurs processus (verrou en base).
- Enregistrer une carte n'est jamais un paiement : `Hooks.Paid` n'est pas appelé.

`Hooks.Event` peut manquer si le serveur s'arrête juste après l'enregistrement : rien
d'indispensable ne doit en dépendre. Dans `Hooks.Paid`, n'utiliser que `tx`.

## Tests

```bash
go test ./...                                        # SQLite
TEST_POSTGRES_DSN="host=… user=… …" go test ./...    # Postgres
```

## Mises à jour

- v0.3.0 : le module s'appelle `github.com/Glingling/subscriptions-sumup` (avant :
  `github.com/Glingling/sumup`). Les paquets gardent leur nom, seuls les imports changent.
- v0.2.0 : `billing_subscriptions` gagne `planned_charge_at timestamptz`. `Migrate`
  l'ajoute ; avec ses propres migrations SQL, l'ajouter avant de déployer.

## Licence

[MIT](LICENSE)
