package handler

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"tradeshield-backend/internal/domain"
	"tradeshield-backend/internal/pkg/razorpay"
	"tradeshield-backend/internal/pkg/response"
	"tradeshield-backend/internal/repository"
)

type CreateOrderReq struct {
	Amount   int    `json:"amount"`   // in paise (e.g. 100 = ₹1.00)
	Receipt  string `json:"receipt,omitempty"`
	Currency string `json:"currency,omitempty"`
}

type CreateOrderRes struct {
	OrderID  string `json:"order_id"`
	Amount   int    `json:"amount"`
	Currency string `json:"currency"`
	KeyID    string `json:"key_id,omitempty"`
}

// CreateOrder handles POST /api/v1/create-order and /api/create-order
func (h *Handler) CreateOrder(w http.ResponseWriter, r *http.Request) {
	var req CreateOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	// Validate amount >= 100 paise (Razorpay requirement)
	if req.Amount < 100 {
		response.Error(w, http.StatusBadRequest, "Amount must be at least 100 paise (₹1.00)")
		return
	}
	if req.Amount > 1000000000 { // ₹1 Crore
		response.Error(w, http.StatusBadRequest, "Amount exceeds maximum single checkout limit (₹1,00,00,000)")
		return
	}

	if req.Currency != "" && req.Currency != "INR" {
		response.Error(w, http.StatusBadRequest, "Only INR currency is currently supported")
		return
	}
	if req.Currency == "" {
		req.Currency = "INR"
	}

	orderReq := razorpay.OrderRequest{
		Amount:   req.Amount,
		Currency: req.Currency,
		Receipt:  req.Receipt,
	}

	orderResp, err := razorpay.CreateOrder(orderReq)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, fmt.Sprintf("Failed to create Razorpay order: %v", err))
		return
	}

	h.store.Lock()
	h.store.PendingOrders[orderResp.ID] = orderResp.Amount
	h.store.Unlock()

	keyID := os.Getenv("RAZORPAY_KEY_ID")
	if keyID == "" {
		keyID = "rzp_test_Tsa2ayJfSJsAw3"
	}

	res := CreateOrderRes{
		OrderID:  orderResp.ID,
		Amount:   orderResp.Amount,
		Currency: orderResp.Currency,
		KeyID:    keyID,
	}
	response.JSON(w, http.StatusOK, res, "Razorpay order created successfully")
}

type VerifyPaymentReq struct {
	OrderID       string `json:"order_id"`
	PaymentID     string `json:"payment_id"`
	Signature     string `json:"signature"`
	PlanID        string `json:"plan_id,omitempty"`
	PlanName      string `json:"plan_name,omitempty"`
	BillingCycle  string `json:"billing_cycle,omitempty"`
	Email         string `json:"email,omitempty"`
	BusinessName  string `json:"business_name,omitempty"`
	ContactPerson string `json:"contact_person,omitempty"`
	Mobile        string `json:"mobile,omitempty"`
	GSTIN         string `json:"gstin,omitempty"`
	Role          string `json:"role,omitempty"`
}

type VerifyPaymentRes struct {
	Success   bool   `json:"success"`
	PaymentID string `json:"payment_id,omitempty"`
	OrderID   string `json:"order_id,omitempty"`
	Message   string `json:"message"`
}

func resolvePlanLabelAndAmount(planID, planName, billingCycle string) (string, float64) {
	id := strings.ToLower(strings.TrimSpace(planID))
	name := strings.ToLower(strings.TrimSpace(planName))
	var label string
	var monthly float64
	switch {
	case id == "growth" || strings.Contains(name, "growth"):
		label = "Growth Plan"
		monthly = 599
	case id == "business" || strings.Contains(name, "business"):
		label = "Business Plan"
		monthly = 1499
	case id == "enterprise" || strings.Contains(name, "enterprise"):
		label = "Enterprise Plan"
		monthly = 2499
	default:
		return planName, 0
	}
	if strings.EqualFold(billingCycle, "annual") {
		return label, monthly * 10 * 1.18
	}
	return label, monthly * 1.18
}

// VerifyPayment handles POST /api/v1/verify-payment and /api/verify-payment
func (h *Handler) VerifyPayment(w http.ResponseWriter, r *http.Request) {
	var req VerifyPaymentReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	if req.OrderID == "" || req.PaymentID == "" || req.Signature == "" {
		response.Error(w, http.StatusBadRequest, "order_id, payment_id and signature are all required")
		return
	}

	isValid, err := razorpay.VerifySignature(req.OrderID, req.PaymentID, req.Signature)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, fmt.Sprintf("Signature verification error: %v", err))
		return
	}

	if !isValid {
		response.JSON(w, http.StatusBadRequest, VerifyPaymentRes{
			Success: false,
			Message: "Razorpay signature verification failed. Tampered or invalid signature.",
		}, "Verification failed")
		return
	}

	planLabel, fallbackINR := resolvePlanLabelAndAmount(req.PlanID, req.PlanName, req.BillingCycle)
	var amountINR float64
	alreadyRecorded := false

	h.store.Lock()
	// Prevent duplicate ledger entries if verify-payment is retried for same order/payment
	for _, j := range h.store.Journals {
		if j.Reference == "MEMBERSHIP_PAYMENT" && (strings.Contains(j.Description, req.PaymentID) || strings.Contains(j.Description, req.OrderID)) {
			alreadyRecorded = true
			break
		}
	}

	if paise, ok := h.store.PendingOrders[req.OrderID]; ok && paise > 0 {
		amountINR = float64(paise) / 100.0
		delete(h.store.PendingOrders, req.OrderID)
	} else if fallbackINR > 0 {
		amountINR = float64(int(fallbackINR + 0.5))
	}

	if !alreadyRecorded {
		cleanEmail := strings.ToLower(strings.TrimSpace(req.Email))
		expiry := time.Now().AddDate(0, 1, 0)
		if strings.EqualFold(req.BillingCycle, "annual") {
			expiry = time.Now().AddDate(1, 0, 0)
		}

		// Update or create SupplierRecord when a supplier purchases a membership plan
		if cleanEmail != "" && !strings.EqualFold(req.Role, "buyer") && planLabel != "" {
			found := false
			for id, sp := range h.store.Suppliers {
				if strings.ToLower(strings.TrimSpace(sp.Email)) == cleanEmail {
					sp.SupplierPlan = planLabel
					sp.PlanExpiry = expiry
					sp.AccountStatus = "Active"
					h.store.Suppliers[id] = sp
					if repository.PG != nil {
						_ = repository.PG.SaveSupplier(sp)
					}
					found = true
					break
				}
			}
			if !found {
				supID := "SUP-" + strings.ToUpper(uuid.New().String()[:8])
				company := strings.TrimSpace(req.BusinessName)
				if company == "" {
					company = cleanEmail
				}
				contact := strings.TrimSpace(req.ContactPerson)
				if contact == "" {
					contact = company
				}
				sp := domain.SupplierRecord{
					SupplierID:         supID,
					CompanyName:        company,
					ContactPerson:      contact,
					Mobile:             strings.TrimSpace(req.Mobile),
					Email:              cleanEmail,
					GSTIN:              strings.ToUpper(strings.TrimSpace(req.GSTIN)),
					KYCDocuments:       []domain.KYCDocument{},
					VerificationStatus: "Pending",
					SupplierPlan:       planLabel,
					PlanExpiry:         expiry,
					AccountStatus:      "Active",
					CreatedAt:          time.Now(),
				}
				h.store.Suppliers[supID] = sp
				if repository.PG != nil {
					_ = repository.PG.SaveSupplier(sp)
				}
			}
		}
	}
	h.store.Unlock()

	if !alreadyRecorded && amountINR > 0 {
		desc := fmt.Sprintf("Verified Razorpay membership payment (%s) | Plan: %s | Order: %s | Payment: %s | Email: %s",
			strings.ToUpper(req.BillingCycle), planLabel, req.OrderID, req.PaymentID, strings.ToLower(strings.TrimSpace(req.Email)))
		_ = h.store.RecordDoubleEntry("", "", "MEMBERSHIP_PAYMENT", desc, "BANK_RAZORPAY_INFLOW", "PLATFORM_REVENUE", amountINR)
	}

	response.JSON(w, http.StatusOK, VerifyPaymentRes{
		Success:   true,
		PaymentID: req.PaymentID,
		OrderID:   req.OrderID,
		Message:   "Payment verified successfully",
	}, "Payment confirmed")
}

func lastTenDigits(phone string) string {
	var b strings.Builder
	for _, r := range phone {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 10 {
		return s[len(s)-10:]
	}
	return s
}

func resolvePlanFromPaidINR(amountINR float64) (string, string) {
	plans := []struct {
		label  string
		cycle  string
		amount float64
	}{
		{"Growth Plan", "monthly", 707},      // 599 + 18% GST
		{"Business Plan", "monthly", 1769},   // 1499 + 18% GST
		{"Enterprise Plan", "monthly", 2949}, // 2499 + 18% GST
		{"Growth Plan", "annual", 7068},      // 5990 + 18% GST
		{"Business Plan", "annual", 17688},   // 14990 + 18% GST
		{"Enterprise Plan", "annual", 29488}, // 24990 + 18% GST
	}
	for _, pl := range plans {
		if math.Abs(amountINR-pl.amount) <= 5 {
			return pl.label, pl.cycle
		}
	}
	return "", ""
}

// SyncCapturedRazorpayPayments reconciles captured payments directly from Razorpay
// so payments made before deploy or when the browser closed early are always reflected
// in SupplierPlan, Today's Collection, Membership Revenue, and Ledger Journals.
func SyncCapturedRazorpayPayments(store *repository.Store) (int, error) {
	payments, err := razorpay.FetchPayments(50)
	if err != nil {
		return 0, err
	}

	synced := 0
	for _, p := range payments {
		if p.Status != "captured" || p.Amount <= 0 {
			continue
		}

		amountINR := float64(p.Amount) / 100.0
		paidAt := time.Unix(p.CreatedAt, 0)
		planLabel, cycle := resolvePlanFromPaidINR(amountINR)
		cleanEmail := strings.ToLower(strings.TrimSpace(p.Email))
		cleanPhone := lastTenDigits(p.Contact)

		store.Lock()
		alreadyRecorded := false
		for _, j := range store.Journals {
			if j.Reference == "MEMBERSHIP_PAYMENT" &&
				(strings.Contains(j.Description, p.ID) || (p.OrderID != "" && strings.Contains(j.Description, p.OrderID))) {
				alreadyRecorded = true
				break
			}
		}

		if !alreadyRecorded && planLabel != "" {
			expiry := paidAt.AddDate(0, 1, 0)
			if cycle == "annual" {
				expiry = paidAt.AddDate(1, 0, 0)
			}
			for id, sp := range store.Suppliers {
				spEmail := strings.ToLower(strings.TrimSpace(sp.Email))
				spPhone := lastTenDigits(sp.Mobile)
				emailMatch := cleanEmail != "" && spEmail == cleanEmail
				phoneMatch := cleanPhone != "" && spPhone != "" && spPhone == cleanPhone
				if emailMatch || phoneMatch {
					if sp.SupplierPlan == "" || sp.SupplierPlan == "Free / Unpaid" || sp.SupplierPlan == "Free" {
						sp.SupplierPlan = planLabel
						sp.PlanExpiry = expiry
						sp.AccountStatus = "Active"
						store.Suppliers[id] = sp
						if repository.PG != nil {
							_ = repository.PG.SaveSupplier(sp)
						}
					}
					break
				}
			}
		}
		store.Unlock()

		if !alreadyRecorded {
			label := planLabel
			if label == "" {
				label = "Razorpay Payment"
			}
			desc := fmt.Sprintf("Synced Razorpay captured payment (%s) | Plan: %s | Order: %s | Payment: %s | Email: %s",
				strings.ToUpper(cycle), label, p.OrderID, p.ID, cleanEmail)
			_ = store.RecordDoubleEntryAt("", "", "MEMBERSHIP_PAYMENT", desc, "BANK_RAZORPAY_INFLOW", "PLATFORM_REVENUE", amountINR, paidAt)
			synced++
		}
	}

	if synced > 0 {
		log.Printf("✅ Synced %d captured Razorpay payment(s) into Admin ledger & supplier plans", synced)
	}
	return synced, nil
}

// SyncAdminPayments handles POST /api/v1/admin/sync-payments
func (h *Handler) SyncAdminPayments(w http.ResponseWriter, r *http.Request) {
	synced, err := SyncCapturedRazorpayPayments(h.store)
	if err != nil {
		response.Error(w, http.StatusBadGateway, fmt.Sprintf("Failed to sync with Razorpay: %v", err))
		return
	}
	response.JSON(w, http.StatusOK, map[string]interface{}{
		"synced_count": synced,
	}, fmt.Sprintf("Reconciled %d captured Razorpay payment(s)", synced))
}
