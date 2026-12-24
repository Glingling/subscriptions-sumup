package subscription

import (
	"time"

	"gorm.io/gorm"
)

// États d'un abonnement.
const (
	None     = "none"     // jamais abonné
	Starting = "starting" // carte enregistrée, premier débit pas encore passé
	Active   = "active"
	PastDue  = "past_due" // échéance refusée, de nouveaux essais sont prévus
	Ended    = "ended"
)

// Sortes de paiements.
const (
	KindCard    = "card"    // enregistrement d'une carte, sans débit
	KindForm    = "form"    // payé par le client dans le formulaire de SumUp
	KindRenewal = "renewal" // échéance d'abonnement, la première comprise
	KindCharge  = "charge"  // débit ponctuel de la carte enregistrée
)

// États d'un paiement.
const (
	Pending = "pending" // demandé, ou issue encore inconnue
	Paid    = "paid"
	Failed  = "failed"  // refusé ; fermé chez SumUp, il ne sera jamais encaissé
	Expired = "expired" // formulaire abandonné
)

// Subscription est l'abonnement d'un propriétaire (compte, paroisse, client…) :
// une ligne par propriétaire, reprise s'il se réabonne.
type Subscription struct {
	Owner    string `gorm:"type:varchar(64);primaryKey"`
	Customer string `gorm:"type:varchar(100);not null"` // identifiant chez SumUp
	Status   string `gorm:"type:varchar(16);not null;index"`

	// Offre en cours, reprise à chaque échéance.
	Plan        string `gorm:"type:varchar(64);not null;default:''"`
	Description string `gorm:"type:varchar(255);not null;default:''"`
	AmountCents int64  `gorm:"not null;default:0"`
	Months      int    `gorm:"not null;default:0"`
	Days        int    `gorm:"not null;default:0"`

	Anchor          int        `gorm:"not null;default:0"` // jour du mois d'origine
	PeriodStart     *time.Time // période payée
	PeriodEnd       *time.Time
	NextChargeAt    *time.Time `gorm:"index"`
	PlannedChargeAt *time.Time // essai déjà prévu quand une nouvelle carte est essayée avant
	Attempts        int        `gorm:"not null;default:0"` // refus depuis l'échéance
	CancelAtEnd     bool       `gorm:"not null;default:false"`

	// Le jeton ne sert qu'avec la clé SumUp du marchand.
	CardToken string `gorm:"type:varchar(100);not null;default:''" json:"-"`
	CardLast4 string `gorm:"type:varchar(4);not null;default:''"`
	CardType  string `gorm:"type:varchar(32);not null;default:''"`

	LockID    string     `gorm:"type:varchar(36);not null;default:''" json:"-"`
	LockUntil *time.Time `json:"-"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Subscription) TableName() string { return "billing_subscriptions" }

// Live : un abonnement court, même en retard de paiement ou bientôt résilié.
func (s *Subscription) Live() bool {
	return s.Status == Active || s.Status == PastDue || s.Status == Starting
}

// Open dit si l'accès payé est ouvert, avec une marge après l'échéance (le temps
// que le débit passe, ou que les essais s'épuisent). Une résiliation ne ferme
// l'accès qu'à la fin de la période, sans marge.
func (s *Subscription) Open(now time.Time, grace time.Duration) bool {
	if s.PeriodEnd == nil {
		return false
	}
	if s.CancelAtEnd || s.Status == Ended {
		grace = 0
	}
	return now.Before(s.PeriodEnd.Add(grace))
}

// Payment est un paiement demandé à SumUp. Son ID est la référence du checkout.
type Payment struct {
	ID          string `gorm:"type:varchar(36);primaryKey"`
	Owner       string `gorm:"type:varchar(64);not null;index"`
	Kind        string `gorm:"type:varchar(16);not null"`
	Status      string `gorm:"type:varchar(16);not null;index"`
	AmountCents int64  `gorm:"not null"`
	Currency    string `gorm:"type:varchar(3);not null"`
	Description string `gorm:"type:varchar(255);not null;default:''"`
	Meta        string `gorm:"type:text;not null;default:''"` // à l'app, rendu tel quel
	Offer       *Offer `gorm:"serializer:json;type:text"`     // KindCard : l'offre à démarrer

	CheckoutID      string     `gorm:"type:varchar(100);not null;default:'';index"`
	TransactionID   string     `gorm:"type:varchar(100);not null;default:''"`
	TransactionCode string     `gorm:"type:varchar(64);not null;default:''"`
	Present         bool       `gorm:"not null;default:false"` // le client est devant l'écran
	SubmittedAt     *time.Time // débit reçu par SumUp, issue attendue
	NextCheckAt     *time.Time // issue inconnue : à relire plus tard
	PeriodStart     *time.Time // KindRenewal payé
	PeriodEnd       *time.Time
	PaidAt          *time.Time
	CreatedAt       time.Time `gorm:"index"`
	UpdatedAt       time.Time
}

func (Payment) TableName() string { return "billing_payments" }

// Migrate crée ou complète les deux tables du module. Une app qui tient ses
// propres migrations SQL peut les créer elle-même (voir schema.sql).
func Migrate(db *gorm.DB) error { return db.AutoMigrate(&Subscription{}, &Payment{}) }
