package enablebanking

// JSON shapes of the Enable Banking API (https://enablebanking.com/docs/api/reference/).
// Amounts stay decimal strings.

// Amount is a decimal amount with its currency.
type Amount struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
}

// Application is the response of GET /application.
type Application struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	KID          string   `json:"kid"`
	Environment  string   `json:"environment"` // SANDBOX or PRODUCTION
	RedirectURLs []string `json:"redirect_urls"`
	Active       bool     `json:"active"`
	Countries    []string `json:"countries"`
	Services     []string `json:"services"`
}

// ASPSP is a bank as listed by GET /aspsps.
type ASPSP struct {
	Name                   string   `json:"name"`
	Country                string   `json:"country"`
	Logo                   string   `json:"logo"`
	PSUTypes               []string `json:"psu_types"`
	MaximumConsentValidity int64    `json:"maximum_consent_validity"` // seconds
	Beta                   bool     `json:"beta"`
	Sandbox                *struct {
		Users []struct {
			Username string `json:"username"`
			Password string `json:"password"`
			OTP      string `json:"otp"`
		} `json:"users"`
	} `json:"sandbox,omitempty"`
	RequiredPSUHeaders []string `json:"required_psu_headers"`
}

// ASPSPRef identifies a bank in requests.
type ASPSPRef struct {
	Name    string `json:"name"`
	Country string `json:"country"`
}

// Access describes the requested consent.
type Access struct {
	ValidUntil   string `json:"valid_until"` // RFC 3339
	Balances     bool   `json:"balances,omitempty"`
	Transactions bool   `json:"transactions,omitempty"`
}

// AuthRequest is the body of POST /auth.
type AuthRequest struct {
	Access      Access   `json:"access"`
	ASPSP       ASPSPRef `json:"aspsp"`
	State       string   `json:"state"`
	RedirectURL string   `json:"redirect_url"`
	PSUType     string   `json:"psu_type"`
}

// AuthResponse is the response of POST /auth.
type AuthResponse struct {
	URL             string `json:"url"`
	AuthorizationID string `json:"authorization_id"`
	PSUIDHash       string `json:"psu_id_hash"`
}

// AccountIdentification is an account number (IBAN or other scheme).
type AccountIdentification struct {
	IBAN  string `json:"iban,omitempty"`
	Other *struct {
		Identification string `json:"identification"`
		SchemeName     string `json:"scheme_name"`
	} `json:"other,omitempty"`
}

// Account is an account as returned in a session.
type Account struct {
	UID                  string                 `json:"uid"`
	IdentificationHash   string                 `json:"identification_hash"`
	IdentificationHashes []string               `json:"identification_hashes"`
	AccountID            *AccountIdentification `json:"account_id"`
	Name                 string                 `json:"name"`
	Details              string                 `json:"details"`
	Product              string                 `json:"product"`
	Currency             string                 `json:"currency"`
	CashAccountType      string                 `json:"cash_account_type"`
	PSUStatus            string                 `json:"psu_status"`
	Usage                string                 `json:"usage"`
}

// Session is the response of POST /sessions (and, partially, GET /sessions/{id}).
type Session struct {
	SessionID string    `json:"session_id"`
	Accounts  []Account `json:"accounts"`
	ASPSP     ASPSPRef  `json:"aspsp"`
	PSUType   string    `json:"psu_type"`
	Access    Access    `json:"access"`
}

// SessionStatus values (GET /sessions/{id}).
const (
	SessionAuthorized = "AUTHORIZED"
	SessionExpired    = "EXPIRED"
	SessionRevoked    = "REVOKED"
	SessionClosed     = "CLOSED"
	SessionCancelled  = "CANCELLED"
	SessionInvalid    = "INVALID"
)

// SessionInfo is the response of GET /sessions/{id}. Accounts are uids.
type SessionInfo struct {
	Status     string   `json:"status"`
	Accounts   []string `json:"accounts"`
	ASPSP      ASPSPRef `json:"aspsp"`
	PSUType    string   `json:"psu_type"`
	Access     Access   `json:"access"`
	Created    string   `json:"created"`
	Authorized string   `json:"authorized"`
	Closed     string   `json:"closed"`
}

// Balance is one balance of an account.
type Balance struct {
	Name                 string `json:"name"`
	BalanceAmount        Amount `json:"balance_amount"`
	BalanceType          string `json:"balance_type"` // CLBD, ITBD, ITAV, CLAV, XPCD, …
	CreditDebitIndicator string `json:"credit_debit_indicator,omitempty"`
	LastChangeDateTime   string `json:"last_change_date_time,omitempty"`
	ReferenceDate        string `json:"reference_date,omitempty"`
}

// Party is a creditor or debtor.
type Party struct {
	Name string `json:"name"`
}

// Transaction is one transaction. Only TransactionAmount, CreditDebitIndicator
// and Status are guaranteed.
type Transaction struct {
	EntryReference          string                 `json:"entry_reference,omitempty"`
	TransactionID           string                 `json:"transaction_id,omitempty"` // unstable, never used for identity
	MerchantCategoryCode    string                 `json:"merchant_category_code,omitempty"`
	TransactionAmount       Amount                 `json:"transaction_amount"`
	Creditor                *Party                 `json:"creditor,omitempty"`
	CreditorAccount         *AccountIdentification `json:"creditor_account,omitempty"`
	Debtor                  *Party                 `json:"debtor,omitempty"`
	DebtorAccount           *AccountIdentification `json:"debtor_account,omitempty"`
	BankTransactionCode     *BankTransactionCode   `json:"bank_transaction_code,omitempty"`
	CreditDebitIndicator    string                 `json:"credit_debit_indicator"` // CRDT or DBIT
	Status                  string                 `json:"status"`                 // BOOK, PDNG, HOLD, …
	BookingDate             string                 `json:"booking_date,omitempty"`
	ValueDate               string                 `json:"value_date,omitempty"`
	TransactionDate         string                 `json:"transaction_date,omitempty"`
	BalanceAfterTransaction *Amount                `json:"balance_after_transaction,omitempty"`
	ReferenceNumber         string                 `json:"reference_number,omitempty"`
	RemittanceInformation   []string               `json:"remittance_information,omitempty"`
	Note                    string                 `json:"note,omitempty"`
}

// BankTransactionCode is the bank's transaction classification.
type BankTransactionCode struct {
	Description string `json:"description,omitempty"`
	Code        string `json:"code,omitempty"`
	SubCode     string `json:"sub_code,omitempty"`
}

// Transaction statuses.
const (
	StatusBooked  = "BOOK"
	StatusPending = "PDNG"
)

// TransactionsQuery parameters of GET /accounts/{uid}/transactions.
type TransactionsQuery struct {
	DateFrom          string // YYYY-MM-DD, inclusive
	DateTo            string // YYYY-MM-DD, inclusive (ignored with strategy longest)
	TransactionStatus string // "" = all
	Strategy          string // "default" or "longest"
}

type transactionsPage struct {
	Transactions    []Transaction `json:"transactions"`
	ContinuationKey string        `json:"continuation_key"`
}
