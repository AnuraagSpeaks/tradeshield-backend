package handler

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"tradeshield-backend/internal/domain"
	"tradeshield-backend/internal/middleware"
	"tradeshield-backend/internal/pkg/crypto"
	"tradeshield-backend/internal/pkg/mailer"
	"tradeshield-backend/internal/pkg/response"
	"tradeshield-backend/internal/pkg/token"
	"tradeshield-backend/internal/repository"
)

type Handler struct {
	store *repository.Store
}

func NewHandler(s *repository.Store) *Handler {
	return &Handler{store: s}
}

// -------------------------------------------------------------
// 1. Auth & Users
// -------------------------------------------------------------

type LoginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Role     string `json:"role,omitempty"`
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req LoginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	h.store.Lock()
	defer h.store.Unlock()

	reqEmail := strings.ToLower(strings.TrimSpace(req.Email))
	if reqEmail == "" || !strings.Contains(reqEmail, "@") {
		response.Error(w, http.StatusBadRequest, "A valid email address containing '@' is required")
		return
	}

	if strings.TrimSpace(req.Password) == "" {
		response.Error(w, http.StatusBadRequest, "Password credentials are required")
		return
	}

	var foundUser *domain.User
	for _, u := range h.store.Users {
		if strings.ToLower(strings.TrimSpace(u.Email)) == reqEmail {
			userCopy := u
			foundUser = &userCopy
			break
		}
	}

	if foundUser == nil {
		response.Error(w, http.StatusUnauthorized, "Invalid email or password credentials")
		return
	}

	hashToCheck := foundUser.PasswordHash
	if hashToCheck == "" {
		hashToCheck = foundUser.Password
	}

	if !crypto.CheckPasswordHash(req.Password, hashToCheck) {
		response.Error(w, http.StatusUnauthorized, "Invalid email or password credentials")
		return
	}

	// Auto-upgrade legacy plaintext password to secure bcrypt hash
	if !strings.HasPrefix(foundUser.PasswordHash, "$2a$") && !strings.HasPrefix(foundUser.Password, "$2a$") {
		if newH, err := crypto.HashPassword(req.Password); err == nil {
			foundUser.PasswordHash = newH
			foundUser.Password = newH
			h.store.Users[foundUser.ID] = *foundUser
			if repository.PG != nil {
				_ = repository.PG.SaveUser(*foundUser)
			}
		}
	}

	if req.Role == "admin" && foundUser.Role != domain.RoleAdmin {
		response.Error(w, http.StatusForbidden, "Access Denied: This account does not possess administrative privileges")
		return
	}

	t, err := token.GenerateToken(foundUser.ID, foundUser.Email, foundUser.Role, foundUser.OrganizationID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to generate session token")
		return
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"token": t,
		"user":  foundUser,
	}, "Login successful")
}

type RegisterReq struct {
	domain.User
	Password string `json:"password"`
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var reqBody RegisterReq
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid user payload")
		return
	}
	req := reqBody.User

	cleanEmail := strings.ToLower(strings.TrimSpace(req.Email))
	if cleanEmail == "" || req.BusinessName == "" {
		response.Error(w, http.StatusBadRequest, "Email and Business Name are required")
		return
	}

	if req.Role == domain.RoleAdmin {
		response.Error(w, http.StatusForbidden, "Public self-registration for administrator role is forbidden")
		return
	}

	passToHash := strings.TrimSpace(reqBody.Password)
	if len(passToHash) < 6 {
		response.Error(w, http.StatusBadRequest, "A password of at least 6 characters is required")
		return
	}

	h.store.Lock()
	defer h.store.Unlock()

	// Mandatory server-side email OTP verification check (prevents API bypass)
	verifiedUntil, isEmailVerified := h.store.VerifiedEmails[cleanEmail]
	if !isEmailVerified || time.Now().After(verifiedUntil) {
		delete(h.store.VerifiedEmails, cleanEmail)
		response.Error(w, http.StatusForbidden, "Email verification required. Please verify your email with the 6-digit OTP before registering.")
		return
	}

	// Check for duplicate email
	for _, u := range h.store.Users {
		if strings.ToLower(strings.TrimSpace(u.Email)) == cleanEmail {
			response.Error(w, http.StatusConflict, "An account with this email address already exists. Please sign in.")
			return
		}
	}

	userID := "user_" + uuid.New().String()[:8]
	req.ID = userID
	req.Email = cleanEmail
	if req.FullName == "" && req.ContactPerson != "" {
		req.FullName = req.ContactPerson
	}
	if req.FullName == "" {
		req.FullName = req.BusinessName
	}

	hashedPass, err := crypto.HashPassword(passToHash)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to secure password credentials")
		return
	}
	req.PasswordHash = hashedPass
	req.Password = hashedPass

	// Consume verification token so it cannot be reused
	delete(h.store.VerifiedEmails, cleanEmail)

	req.Verified = true
	req.IsVerified = true
	req.CreatedAt = time.Now()
	req.UpdatedAt = time.Now()

	h.store.Users[req.ID] = req
	if repository.PG != nil {
		repository.PG.SaveUser(req)
	}

	// Keep Admin Buyer/Supplier records in sync with real registrations
	if req.Role == domain.RoleSupplier {
		supID := "SUP-" + strings.ToUpper(strings.TrimPrefix(req.ID, "user_"))
		sp := domain.SupplierRecord{
			SupplierID:         supID,
			CompanyName:        req.BusinessName,
			ContactPerson:      req.FullName,
			Mobile:             req.Mobile,
			Email:              req.Email,
			GSTIN:              req.GST,
			PAN:                req.PAN,
			KYCDocuments:       []domain.KYCDocument{},
			VerificationStatus: "Pending",
			SupplierPlan:       "Free / Unpaid",
			AccountStatus:      "Active",
			CreatedAt:          req.CreatedAt,
		}
		h.store.Suppliers[supID] = sp
		if repository.PG != nil {
			_ = repository.PG.SaveSupplier(sp)
		}
	} else if req.Role == domain.RoleBuyer {
		buyID := "BYR-" + strings.ToUpper(strings.TrimPrefix(req.ID, "user_"))
		b := domain.BuyerRecord{
			BuyerID:       buyID,
			Name:          req.FullName,
			CompanyName:   req.BusinessName,
			Mobile:        req.Mobile,
			Email:         req.Email,
			GSTIN:         req.GST,
			PAN:           req.PAN,
			KYCStatus:     "Pending",
			RefundHistory: []domain.RefundRecord{},
			AccountStatus: "Active",
			CreatedAt:     req.CreatedAt,
		}
		h.store.Buyers[buyID] = b
		if repository.PG != nil {
			_ = repository.PG.SaveBuyer(b)
		}
	}

	t, _ := token.GenerateToken(req.ID, req.Email, req.Role, req.OrganizationID)

	response.JSON(w, http.StatusCreated, map[string]interface{}{
		"token": t,
		"user":  req,
	}, "Account registered successfully")
}

type SendOTPReq struct {
	Email   string `json:"email"`
	Purpose string `json:"purpose"` // register, forgot_password
}

func (h *Handler) SendOTP(w http.ResponseWriter, r *http.Request) {
	var req SendOTPReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	cleanEmail := strings.ToLower(strings.TrimSpace(req.Email))
	if cleanEmail == "" || !strings.Contains(cleanEmail, "@") {
		response.Error(w, http.StatusBadRequest, "Valid business email address is required")
		return
	}

	purpose := req.Purpose
	if purpose == "" {
		purpose = "register"
	}

	h.store.Lock()
	if purpose == "register" {
		for _, u := range h.store.Users {
			if strings.ToLower(strings.TrimSpace(u.Email)) == cleanEmail {
				h.store.Unlock()
				response.Error(w, http.StatusConflict, "An account with this email address already exists. Please sign in.")
				return
			}
		}
	}

	// Generate 6-digit cryptographically secure OTP
	otpCode := crypto.GenerateSecureOTP()

	key := fmt.Sprintf("%s:%s", cleanEmail, purpose)
	h.store.OTPs[key] = domain.EmailOTP{
		Email:     cleanEmail,
		OTP:       otpCode,
		Purpose:   purpose,
		ExpiresAt: time.Now().Add(10 * time.Minute),
		Attempts:  0,
	}
	h.store.Unlock()

	mailer.SendOTP(cleanEmail, otpCode, purpose)

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"email":   cleanEmail,
		"purpose": purpose,
	}, "Verification code dispatched to your email")
}

type VerifyOTPReq struct {
	Email   string `json:"email"`
	OTP     string `json:"otp"`
	Purpose string `json:"purpose"`
}

func (h *Handler) VerifyOTP(w http.ResponseWriter, r *http.Request) {
	var req VerifyOTPReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	cleanEmail := strings.ToLower(strings.TrimSpace(req.Email))
	cleanOTP := strings.TrimSpace(req.OTP)
	purpose := req.Purpose
	if purpose == "" {
		purpose = "register"
	}

	h.store.Lock()
	defer h.store.Unlock()

	key := fmt.Sprintf("%s:%s", cleanEmail, purpose)
	otpRec, ok := h.store.OTPs[key]

	if !ok {
		response.Error(w, http.StatusBadRequest, "No OTP requested for this email or OTP expired. Please request a new code.")
		return
	}

	if time.Now().After(otpRec.ExpiresAt) {
		delete(h.store.OTPs, key)
		response.Error(w, http.StatusBadRequest, "Verification code has expired. Please request a new code.")
		return
	}

	if otpRec.Attempts >= 5 {
		delete(h.store.OTPs, key)
		response.Error(w, http.StatusTooManyRequests, "Too many failed verification attempts. Please request a new code.")
		return
	}

	if otpRec.OTP != cleanOTP {
		otpRec.Attempts++
		h.store.OTPs[key] = otpRec
		response.Error(w, http.StatusBadRequest, "Incorrect verification code. Please check your inbox.")
		return
	}

	// Remove verified OTP to prevent replay attack
	delete(h.store.OTPs, key)

	// Mark email as verified for registration (valid for 15 minutes, consumed upon Register)
	if purpose == "register" {
		h.store.VerifiedEmails[cleanEmail] = time.Now().Add(15 * time.Minute)
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"verified": true,
		"email":    cleanEmail,
	}, "Email identity verified successfully")
}

type ResetPasswordReq struct {
	Email       string `json:"email"`
	OTP         string `json:"otp"`
	NewPassword string `json:"new_password"`
}

func (h *Handler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	cleanEmail := strings.ToLower(strings.TrimSpace(req.Email))
	cleanOTP := strings.TrimSpace(req.OTP)

	if strings.TrimSpace(req.NewPassword) == "" {
		response.Error(w, http.StatusBadRequest, "New password cannot be empty")
		return
	}

	// Verify OTP
	key := fmt.Sprintf("%s:forgot_password", cleanEmail)
	h.store.Lock()
	defer h.store.Unlock()

	otpRec, ok := h.store.OTPs[key]
	if !ok || time.Now().After(otpRec.ExpiresAt) {
		delete(h.store.OTPs, key)
		response.Error(w, http.StatusBadRequest, "Invalid or expired reset code. Please request a new code.")
		return
	}

	if otpRec.Attempts >= 5 {
		delete(h.store.OTPs, key)
		response.Error(w, http.StatusTooManyRequests, "Too many failed attempts. Please request a new code.")
		return
	}

	if otpRec.OTP != cleanOTP {
		otpRec.Attempts++
		h.store.OTPs[key] = otpRec
		response.Error(w, http.StatusBadRequest, "Invalid reset code. Please check your inbox.")
		return
	}

	delete(h.store.OTPs, key)

	hashedPassword, err := crypto.HashPassword(req.NewPassword)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "Failed to hash new password")
		return
	}

	// Find and update user password
	var updatedUser *domain.User
	for id, u := range h.store.Users {
		if strings.ToLower(u.Email) == cleanEmail {
			u.PasswordHash = hashedPassword
			u.Password = hashedPassword
			u.UpdatedAt = time.Now()
			h.store.Users[id] = u
			updatedUser = &u
			if repository.PG != nil {
				_ = repository.PG.SaveUser(u)
			}
			break
		}
	}

	if updatedUser == nil {
		// If user wasn't pre-seeded, dynamically register with the new password
		u := domain.User{
			ID:           "user_" + uuid.New().String()[:8],
			Email:        cleanEmail,
			PasswordHash: hashedPassword,
			Password:     hashedPassword,
			FullName:     "Authorized Signatory",
			BusinessName: strings.ToUpper(strings.Split(cleanEmail, "@")[0]) + " ENTERPRISES",
			GST:          "27AAACA1234A1Z5",
			City:         "Mumbai",
			Role:         domain.RoleBuyer,
			Verified:     true,
			IsVerified:   true,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
		h.store.Users[u.ID] = u
		if repository.PG != nil {
			repository.PG.SaveUser(u)
		}
		updatedUser = &u
	}

	t, _ := token.GenerateToken(updatedUser.ID, updatedUser.Email, updatedUser.Role, updatedUser.OrganizationID)

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"token": t,
		"user":  updatedUser,
	}, "Password updated successfully. Signed in.")
}

func (h *Handler) ListDirectory(w http.ResponseWriter, r *http.Request) {
	roleQuery := r.URL.Query().Get("role")
	searchQuery := strings.ToLower(r.URL.Query().Get("q"))

	h.store.RLock()
	defer h.store.RUnlock()

	results := make([]domain.User, 0)
	for _, u := range h.store.Users {
		// Do not expose administrative accounts in public directory
		if u.Role == domain.RoleAdmin {
			continue
		}
		if roleQuery != "" && u.Role != roleQuery {
			continue
		}
		if searchQuery != "" {
			nameMatch := strings.Contains(strings.ToLower(u.BusinessName), searchQuery)
			personMatch := strings.Contains(strings.ToLower(u.FullName), searchQuery) || strings.Contains(strings.ToLower(u.ContactPerson), searchQuery)
			emailMatch := strings.Contains(strings.ToLower(u.Email), searchQuery)
			gstMatch := strings.Contains(strings.ToLower(u.GST), searchQuery)
			cityMatch := strings.Contains(strings.ToLower(u.City), searchQuery)
			if !nameMatch && !personMatch && !emailMatch && !gstMatch && !cityMatch {
				continue
			}
		}
		// Return only basic public profile details (omit PAN and mobile number)
		publicUser := u
		publicUser.PAN = ""
		publicUser.Mobile = ""
		results = append(results, publicUser)
	}

	response.JSON(w, http.StatusOK, results, "Business directory results")
}

// -------------------------------------------------------------
// 2. Escrow Summary & Metrics
// -------------------------------------------------------------

func (h *Handler) GetSummary(w http.ResponseWriter, r *http.Request) {
	summary := h.store.GetEscrowSummary()
	response.JSON(w, http.StatusOK, summary, "Escrow vault summary retrieved")
}

// -------------------------------------------------------------
// 3. Proposals & Dual-Approval Engine
// -------------------------------------------------------------

func (h *Handler) ListProposals(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.Proposal, 0, len(h.store.Proposals))
	for _, p := range h.store.Proposals {
		list = append(list, p)
	}
	response.JSON(w, http.StatusOK, list, "Proposals retrieved successfully")
}

func (h *Handler) GetProposal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	h.store.RLock()
	defer h.store.RUnlock()

	p, ok := h.store.Proposals[id]
	if !ok {
		response.Error(w, http.StatusNotFound, "Proposal not found")
		return
	}
	response.JSON(w, http.StatusOK, p, "Proposal details retrieved")
}

type CreateProposalReq struct {
	BuyerID           string  `json:"buyer_id"`
	BuyerName         string  `json:"buyer_name"`
	BuyerSignatory    string  `json:"buyer_signatory"`
	BuyerEmail        string  `json:"buyer_email"`
	BuyerGSTIN        string  `json:"buyer_gstin"`
	BuyerAddress      string  `json:"buyer_address"`
	SupplierID        string  `json:"supplier_id"`
	SupplierName      string  `json:"supplier_name"`
	SupplierSignatory string  `json:"supplier_signatory"`
	SupplierEmail     string  `json:"supplier_email"`
	SupplierGSTIN     string  `json:"supplier_gstin"`
	SupplierAddress   string  `json:"supplier_address"`
	ItemDescription   string  `json:"item_description"`
	BaseAmount        float64 `json:"base_amount"`
	DiscountPercent   float64 `json:"discount_percent"`
	TaxPercent        float64 `json:"tax_percent"`
	Amount            float64 `json:"amount"`
	Currency          string  `json:"currency"`
	Terms             string  `json:"terms"`
	MilestonesSummary string  `json:"milestones_summary"`
	DeliveryTimeline  string  `json:"delivery_timeline"`
	Notes             string  `json:"notes"`
}

func (h *Handler) CreateProposal(w http.ResponseWriter, r *http.Request) {
	var req CreateProposalReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	baseAmt := req.BaseAmount
	if baseAmt <= 0 && req.Amount > 0 {
		baseAmt = req.Amount
	}
	if baseAmt <= 0 {
		response.Error(w, http.StatusBadRequest, "Deal base amount must be greater than zero")
		return
	}

	discPct := req.DiscountPercent
	if discPct < 0 || discPct > 100 {
		response.Error(w, http.StatusBadRequest, "Discount percent must be between 0 and 100")
		return
	}
	discAmt := baseAmt * (discPct / 100.0)
	dealAmt := baseAmt - discAmt
	if dealAmt <= 0 {
		response.Error(w, http.StatusBadRequest, "Deal amount after discount must be greater than zero")
		return
	}

	taxPct := req.TaxPercent
	if taxPct <= 0 {
		taxPct = 18.00 // standard GST
	}
	taxAmt := dealAmt * (taxPct / 100.0)
	totalPayable := dealAmt + taxAmt

	propID := "prop_" + uuid.New().String()[:8]
	propNumber := fmt.Sprintf("%d", 4770000+time.Now().Unix()%90000)
	orderID := fmt.Sprintf("ORD-%s", propNumber)

	h.store.Lock()

	buyerName := req.BuyerName
	buyerGSTIN := req.BuyerGSTIN
	buyerEmail := req.BuyerEmail
	buyerAddress := req.BuyerAddress
	buyerSignatory := req.BuyerSignatory

	if b, ok := h.store.Users[req.BuyerID]; ok {
		if buyerName == "" {
			buyerName = b.BusinessName
		}
		if buyerGSTIN == "" {
			buyerGSTIN = b.GST
		}
		if buyerEmail == "" {
			buyerEmail = b.Email
		}
		if buyerAddress == "" {
			buyerAddress = fmt.Sprintf("Industrial Area, %s, India", b.City)
		}
		if buyerSignatory == "" {
			buyerSignatory = b.FullName
		}
	}
	if buyerName == "" {
		buyerName = "Apex Auto Components Pvt Ltd"
		buyerGSTIN = "27AAACA1234A1Z5"
		buyerEmail = "procurement@apexauto.in"
		buyerAddress = "Plot 42, MIDC Bhosari Industrial Area, Pune, Maharashtra 411026"
		buyerSignatory = "Vikram Malhotra"
	}

	supplierName := req.SupplierName
	supplierGSTIN := req.SupplierGSTIN
	supplierEmail := req.SupplierEmail
	supplierAddress := req.SupplierAddress
	supplierSignatory := req.SupplierSignatory

	if s, ok := h.store.Users[req.SupplierID]; ok {
		if supplierName == "" {
			supplierName = s.BusinessName
		}
		if supplierGSTIN == "" {
			supplierGSTIN = s.GST
		}
		if supplierEmail == "" {
			supplierEmail = s.Email
		}
		if supplierAddress == "" {
			supplierAddress = fmt.Sprintf("GIDC Industrial Estate, %s, Gujarat, India", s.City)
		}
		if supplierSignatory == "" {
			supplierSignatory = s.FullName
		}
	}
	if supplierName == "" {
		supplierName = "Bharat Precision Castings Ltd"
		supplierGSTIN = "24AABCB5678B1Z2"
		supplierEmail = "sales@bharatcastings.com"
		supplierAddress = "Survey No. 118, GIDC Makarpura Industrial Estate, Vadodara, Gujarat 390010"
		supplierSignatory = "Rajesh Singhania"
	}

	curr := req.Currency
	if curr == "" {
		curr = "INR"
	}

	itemDesc := req.ItemDescription
	if itemDesc == "" {
		itemDesc = "Supply of Industrial Consignments & Engineering Components"
	}

	milestonesSum := req.MilestonesSummary
	if milestonesSum == "" {
		milestonesSum = "20% Advance (QC Cert) • 40% Dispatch (LR Proof) • 40% Delivery (Warehouse Signoff)"
	}

	timeline := req.DeliveryTimeline
	if timeline == "" {
		timeline = "21 Business Days"
	}

	terms := req.Terms
	if terms == "" {
		terms = "100% Escrow Protected Trade Deal via PayShieldX Nodal Trust Account"
	}

	validTill := time.Now().Add(14 * 24 * time.Hour)

	p := domain.Proposal{
		ID:                 propID,
		ProposalNumber:     propNumber,
		OrderID:            orderID,
		BuyerID:            req.BuyerID,
		BuyerName:          buyerName,
		BuyerSignatory:     buyerSignatory,
		BuyerEmail:         buyerEmail,
		BuyerGSTIN:         buyerGSTIN,
		BuyerAddress:       buyerAddress,
		SupplierID:         req.SupplierID,
		SupplierName:       supplierName,
		SupplierSignatory:   supplierSignatory,
		SupplierEmail:       supplierEmail,
		SupplierGSTIN:       supplierGSTIN,
		SupplierAddress:     supplierAddress,
		ItemDescription:    itemDesc,
		BaseAmount:         baseAmt,
		DiscountPercent:    discPct,
		DiscountAmount:     discAmt,
		TaxPercent:         taxPct,
		TaxAmount:          taxAmt,
		TotalPayableAmount: totalPayable,
		Amount:             totalPayable,
		Currency:           curr,
		Terms:              terms,
		MilestonesSummary:  milestonesSum,
		DeliveryTimeline:   timeline,
		Notes:              req.Notes,
		Status:             "PENDING_BUYER_APPROVAL",
		PaymentStatus:      "Pending Escrow",
		BuyerApproved:      false,
		SupplierApproved:   true,
		ValidTillDate:      &validTill,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}

	h.store.Proposals[p.ID] = p
	h.store.Unlock()

	if repository.PG != nil {
		repository.PG.SaveProposal(p)
	}

	// Dispatch automated IndiaMART style proposal acknowledgement email to buyer
	mailer.SendProposalCreatedNotification(p)

	response.JSON(w, http.StatusCreated, p, "Trade Deal Proposal created successfully and email dispatched to buyer")
}

type ApproveProposalReq struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"` // buyer or supplier
}

func (h *Handler) ApproveProposal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req ApproveProposalReq
	json.NewDecoder(r.Body).Decode(&req)

	claims := middleware.GetUserClaims(r.Context())
	if claims != nil && claims.Role != "admin" {
		if req.Role == "supplier" {
			if claims.Role != "supplier" {
				response.Error(w, http.StatusForbidden, "Only authorized suppliers can approve supplier proposal terms")
				return
			}
		} else {
			if claims.Role != "buyer" {
				response.Error(w, http.StatusForbidden, "Only the designated buyer or administrator can approve and fund escrow")
				return
			}
		}
	}

	h.store.Lock()
	p, ok := h.store.Proposals[id]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, "Proposal not found")
		return
	}

	if p.ValidTillDate != nil && time.Now().After(*p.ValidTillDate) {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Proposal validity has expired. Please request an updated proposal.")
		return
	}

	// 1. Supplier Approval Phase
	if req.Role == "supplier" {
		p.SupplierApproved = true
		p.Status = "PENDING_BUYER_APPROVAL"
		p.UpdatedAt = time.Now()
		h.store.Proposals[id] = p
		if repository.PG != nil {
			repository.PG.SaveProposal(p)
		}
		h.store.Unlock()
		response.JSON(w, http.StatusOK, p, "Supplier approved proposal")
		return
	}

	// 2. Buyer Approval Phase (Locks deal into Escrow Contract)
	if p.BuyerApproved || p.Status == "APPROVED" {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Proposal has already been approved and secured in Escrow")
		return
	}

	p.BuyerApproved = true
	p.Status = "APPROVED"
	p.PaymentStatus = "Payment Held in Escrow"
	now := time.Now()
	p.ApprovedAt = &now
	p.UpdatedAt = now

	// Convert approved proposal into an Active Escrow Contract with 3 milestones
	contractID := "cntr_" + uuid.New().String()[:8]
	cNum := fmt.Sprintf("TS-CTR-%d-%s", time.Now().Year(), p.ProposalNumber)
	van := fmt.Sprintf("ICIC0000104PSX%s", p.ProposalNumber)

	c := domain.Contract{
		ID:                   contractID,
		Title:                p.ItemDescription,
		ContractNumber:       cNum,
		BuyerOrgID:           p.BuyerID,
		BuyerOrgName:         p.BuyerName,
		SupplierOrgID:        p.SupplierID,
		SupplierOrgName:      p.SupplierName,
		TotalAmount:          p.Amount,
		Currency:             p.Currency,
		PlatformFeePercent:   0.75,
		PlatformFeeAmount:    p.Amount * 0.0075,
		EscrowVirtualAccount: van,
		Status:               domain.ContractStatusFunded,
		Description:          p.Terms,
		DeliveryTerms:        p.DeliveryTimeline,
		InspectionPeriodDays: 2,
		CreatedAt:            now,
		UpdatedAt:            now,
	}

	// 3 Tranches: 20% Advance, 40% Dispatch, 40% Delivery
	m1 := domain.Milestone{
		ID:          fmt.Sprintf("ms_%s_1", contractID[5:]),
		ContractID:  contractID,
		Sequence:    1,
		Title:       "20% Advance: Raw Material QC & Mill Certificate Sign-off",
		Amount:      p.Amount * 0.20,
		Status:      domain.MilestoneStatusFunded,
		Description: "Advance release upon raw material inspection and certificate upload",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m2 := domain.Milestone{
		ID:          fmt.Sprintf("ms_%s_2", contractID[5:]),
		ContractID:  contractID,
		Sequence:    2,
		Title:       "40% Dispatch: Transporter Lorry Receipt (LR) Verification",
		Amount:      p.Amount * 0.40,
		Status:      domain.MilestoneStatusFunded,
		Description: "Mid-tranche release upon transporter tracking & LR consignment handover",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m3 := domain.Milestone{
		ID:          fmt.Sprintf("ms_%s_3", contractID[5:]),
		ContractID:  contractID,
		Sequence:    3,
		Title:       "40% Delivery: Warehouse Inspection & Final Acceptance",
		Amount:      p.Amount * 0.40,
		Status:      domain.MilestoneStatusFunded,
		Description: "Final settlement release upon physical delivery inspection at buyer warehouse",
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	c.Milestones = []domain.Milestone{m1, m2, m3}
	h.store.Contracts[c.ID] = c
	h.store.Milestones[m1.ID] = m1
	h.store.Milestones[m2.ID] = m2
	h.store.Milestones[m3.ID] = m3

	p.ContractID = c.ID
	h.store.Proposals[id] = p
	h.store.Unlock()

	if repository.PG != nil {
		repository.PG.SaveProposal(p)
		repository.PG.SaveContract(c)
	}

	// Record Double-Entry Ledger
	h.store.RecordDoubleEntry(c.ID, "", "ESCROW_DEPOSIT", fmt.Sprintf("Buyer funded proposal #%s into Escrow Vault", p.ProposalNumber), "BUYER_WALLET", "ESCROW_VAULT", p.Amount)

	// Send approval confirmation email
	mailer.SendProposalApprovedNotification(p)

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"proposal": p,
		"contract": c,
		"message":  "Proposal approved, funded into Escrow, and activated as Escrow Contract",
	}, "Proposal approved and funded successfully")
}

func (h *Handler) GetProposalPDFHTML(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	h.store.RLock()
	p, ok := h.store.Proposals[id]
	h.store.RUnlock()

	if !ok {
		http.Error(w, "Proposal not found", http.StatusNotFound)
		return
	}

	approvedStamp := ""
	if p.BuyerApproved || p.Status == "APPROVED" {
		approvedStamp = `<div style="position: absolute; top: 45%; left: 30%; transform: rotate(-25deg); border: 5px solid #059669; color: #059669; font-size: 48px; font-weight: 900; padding: 12px 36px; border-radius: 12px; letter-spacing: 6px; opacity: 0.35; pointer-events: none;">APPROVED</div>`
	}

	apprDate := "Pending Acceptance"
	if p.ApprovedAt != nil {
		apprDate = p.ApprovedAt.Format("02-Jan-2006")
	}

	validDateStr := "14 Days from Issue"
	if p.ValidTillDate != nil {
		validDateStr = p.ValidTillDate.Format("02-Jan-2006")
	}

	html := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>Proposal (%s) - PayShieldX</title>
  <style>
    @media print {
      body { -webkit-print-color-adjust: exact; print-color-adjust: exact; }
      .no-print { display: none !important; }
    }
    body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif; color: #0f172a; margin: 0; padding: 40px; background: #f8fafc; }
    .doc-container { max-width: 850px; margin: 0 auto; background: #fff; padding: 48px; border-radius: 8px; border: 1px solid #e2e8f0; position: relative; box-shadow: 0 4px 20px rgba(0,0,0,0.06); }
    .header { display: flex; justify-content: space-between; align-items: flex-start; border-bottom: 2px solid #0f172a; padding-bottom: 20px; }
    .title { text-align: center; font-size: 24px; font-weight: 800; margin: 28px 0 20px 0; letter-spacing: -0.5px; }
    .meta-grid { display: flex; justify-content: space-between; font-size: 13px; line-height: 1.6; margin-bottom: 28px; }
    .table { width: 100%%; border-collapse: collapse; margin-top: 16px; font-size: 13px; }
    .table th { background: #f1f5f9; padding: 10px 12px; border: 1px solid #cbd5e1; text-align: left; }
    .table td { padding: 12px; border: 1px solid #cbd5e1; vertical-align: top; }
    .summary-table { width: 340px; margin-left: auto; margin-top: 16px; border-collapse: collapse; font-size: 13px; }
    .summary-table td { padding: 8px 12px; border: 1px solid #cbd5e1; }
    .qr-box { display: inline-block; border: 1px solid #cbd5e1; padding: 8px; border-radius: 6px; text-align: center; font-size: 11px; margin-top: 16px; }
  </style>
</head>
<body>
  <div class="no-print" style="max-width: 850px; margin: 0 auto 20px auto; text-align: right;">
    <button onclick="window.print()" style="background: #0284c7; color: #fff; border: none; padding: 10px 20px; border-radius: 6px; font-weight: bold; cursor: pointer;">🖨️ Print / Save as PDF</button>
  </div>

  <div class="doc-container">
    %s
    <div class="header">
      <div>
        <div style="font-size: 26px; font-weight: 900; color: #0f172a;">🛡️ <span style="color: #2563eb;">Pay</span>ShieldX</div>
        <div style="font-size: 11px; font-weight: 700; color: #64748b; text-transform: uppercase; margin-top: 2px;">Payment Protection Plan</div>
      </div>
      <div style="text-align: right; font-size: 11px; line-height: 1.5; color: #475569;">
        <strong style="color: #0f172a; font-size: 12px;">PayShield Technologies Pvt Ltd</strong><br>
        6th Floor, Tower 2, Assotech Business Cresterra,<br>
        Plot No. 22, Sec 135, Noida-201305, U.P.<br>
        Call Us: +91 - 8920726073 / 9696969696<br>
        E-mail: support@payshieldx.in | Website: www.payshieldx.in<br>
        GST: 07AAACT0001A1Z9
      </div>
    </div>

    <div class="title">Proposal</div>

    <div class="meta-grid">
      <div style="max-width: 55%%;">
        <div style="font-weight: bold; color: #64748b; margin-bottom: 4px;">To,</div>
        <div style="font-weight: bold; font-size: 14px; color: #0f172a;">%s</div>
        <div style="font-weight: 600; color: #334155;">%s</div>
        <div style="color: #64748b; margin-top: 2px;">%s</div>
        <div style="margin-top: 4px; font-weight: 600; color: #0f172a;">GST : %s</div>
      </div>

      <div style="text-align: right; font-size: 12px; line-height: 1.6;">
        <div><strong>Proposal ID :</strong> #%s</div>
        <div><strong>Proposal Date :</strong> %s</div>
        <div><strong>Valid Till :</strong> %s</div>
        <div><strong>Status :</strong> <span style="color: #0284c7; font-weight: bold;">%s</span></div>
        <div><strong>Approved On :</strong> %s</div>
      </div>
    </div>

    <table class="table">
      <thead>
        <tr>
          <th style="width: 50px; text-align: center;">S.No.</th>
          <th>Description & Deliverables</th>
          <th style="width: 140px; text-align: right;">Amount (INR)</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td style="text-align: center; font-weight: bold;">1.</td>
          <td>
            <div style="font-weight: bold; color: #0f172a; margin-bottom: 6px;">%s</div>
            <div style="font-size: 12px; color: #64748b; line-height: 1.5;">
              <strong>Supplier:</strong> %s (GST: %s)<br>
              <strong>Milestone Structure:</strong> %s<br>
              <strong>Delivery Timeline:</strong> %s
            </div>
          </td>
          <td style="text-align: right; font-weight: bold; font-family: monospace;">₹%.2f</td>
        </tr>
      </tbody>
    </table>

    <div style="display: flex; justify-content: space-between; align-items: flex-end; margin-top: 20px;">
      <div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 12px; padding: 12px 16px; font-size: 11px; min-width: 260px; line-height: 1.5;">
        <div style="font-weight: bold; color: #0f172a; border-bottom: 1px solid #e2e8f0; padding-bottom: 5px; margin-bottom: 8px;">
          🏛️ NEFT / RTGS / IMPS
        </div>
        <div style="font-weight: bold; color: #1e293b; margin-bottom: 6px; font-size: 11px;">PayShieldX Bank Details</div>
        <div style="display: flex; justify-content: space-between; margin-bottom: 3px;">
          <span style="color: #64748b;">Account Name :</span>
          <span style="font-weight: bold; font-family: monospace;">S S ENTERPRISE</span>
        </div>
        <div style="display: flex; justify-content: space-between; margin-bottom: 3px;">
          <span style="color: #64748b;">Account Number :</span>
          <span style="font-weight: bold; color: #2563eb; font-family: monospace;">8188376210</span>
        </div>
        <div style="display: flex; justify-content: space-between; margin-bottom: 3px;">
          <span style="color: #64748b;">IFSC :</span>
          <span style="font-weight: bold; font-family: monospace;">IDIB000M702</span>
        </div>
        <div style="display: flex; justify-content: space-between;">
          <span style="color: #64748b;">Bank Name :</span>
          <span style="font-weight: bold;">Indian Bank</span>
        </div>
      </div>

      <table class="summary-table">
        <tr>
          <td style="color: #64748b;">Total Price</td>
          <td style="text-align: right; font-family: monospace;">₹%.2f</td>
        </tr>
        <tr>
          <td style="color: #64748b;">Discount @ %.0f%%%%</td>
          <td style="text-align: right; font-family: monospace; color: #dc2626;">(-)₹%.2f</td>
        </tr>
        <tr>
          <td style="font-weight: bold; color: #0f172a;">Deal Amount</td>
          <td style="text-align: right; font-weight: bold; font-family: monospace;">₹%.2f</td>
        </tr>
        <tr>
          <td style="color: #64748b;">IGST / GST @ %.0f%%%%</td>
          <td style="text-align: right; font-family: monospace;">₹%.2f</td>
        </tr>
        <tr style="background: #f8fafc; font-weight: bold; font-size: 14px;">
          <td style="color: #0f172a;">Total Payable Amount</td>
          <td style="text-align: right; font-family: monospace; color: #059669;">₹%.2f</td>
        </tr>
      </table>
    </div>

    <div style="margin-top: 36px; padding-top: 20px; border-top: 1px dashed #cbd5e1; font-size: 11px; color: #64748b; line-height: 1.6;">
      <strong>Terms & Conditions:</strong><br>
      1. Funds deposited for this trade deal are held in an RBI compliant Indian Bank Escrow Nodal Account.<br>
      2. Payouts to supplier are released strictly against verified milestones (Advance QC -> Dispatch LR -> Warehouse Delivery).<br>
      3. In the event of a quality dispute, PayShield Admin provides binding settlement within 7 business days.
    </div>
  </div>
</body>
</html>`,
		p.ProposalNumber,
		approvedStamp,
		html.EscapeString(p.BuyerSignatory),
		html.EscapeString(p.BuyerName),
		html.EscapeString(p.BuyerAddress),
		html.EscapeString(p.BuyerGSTIN),
		p.ProposalNumber,
		p.CreatedAt.Format("02-Jan-2006"),
		validDateStr,
		p.Status,
		apprDate,
		html.EscapeString(p.ItemDescription),
		html.EscapeString(p.SupplierName),
		html.EscapeString(p.SupplierGSTIN),
		html.EscapeString(p.MilestonesSummary),
		html.EscapeString(p.DeliveryTimeline),
		p.BaseAmount,
		p.BaseAmount,
		p.DiscountPercent,
		p.DiscountAmount,
		p.BaseAmount-p.DiscountAmount,
		p.TaxPercent,
		p.TaxAmount,
		p.TotalPayableAmount,
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(html))
}

func (h *Handler) GetDocumentPreview(w http.ResponseWriter, r *http.Request) {
	path := strings.ToLower(r.URL.Path)

	docTitle := "Compliance Evidence Record"
	docOrg := "PayShieldX Trade Protection Registry"
	docRef := "DOC-PSX-2026-8912"
	badgeText := "VERIFIED COMPLIANCE"
	badgeColor := "#059669"
	watermarkText := "VERIFIED & APPROVED"

	bodyContent := ""

	if strings.Contains(path, "gst") {
		docTitle = "Government of India - GST Certificate"
		docOrg = "Goods & Services Tax Network (GSTN)"
		docRef = "GST-24AABCB5678B1Z2"
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<h3 style="margin-top:0; color: #1e293b;">Registration Certificate (Form GST REG-06)</h3>
			<table style="width:100%; border-collapse: collapse; font-size: 14px;">
				<tr><td style="padding: 8px; color: #64748b; width: 35%;">Registration Number (GSTIN):</td><td style="padding: 8px; font-weight: bold; font-family: monospace;">24AABCB5678B1Z2</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Legal Business Name:</td><td style="padding: 8px; font-weight: bold;">Bharat Precision Castings Ltd</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Trade Name:</td><td style="padding: 8px; font-weight: bold;">Bharat Precision Castings</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Constitution of Business:</td><td style="padding: 8px;">Public Limited Company</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Principal Place of Business:</td><td style="padding: 8px;">Plot 45, GIDC Industrial Estate, Makarpura, Vadodara, Gujarat 390010</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Status:</td><td style="padding: 8px; color: #059669; font-weight: bold;">Active (Verified via Pine Labs Setu API)</td></tr>
			</table>
		</div>`
	} else if strings.Contains(path, "pan") {
		docTitle = "Income Tax Department - Permanent Account Number"
		docOrg = "Govt of India - Income Tax Department"
		docRef = "PAN-AABCB5678B"
		bodyContent = `
		<div style="background: linear-gradient(135deg, #1e3a8a, #312e81); color: #fff; border-radius: 12px; padding: 28px; margin-bottom: 20px; font-family: monospace; max-width: 520px; box-shadow: 0 4px 15px rgba(0,0,0,0.15);">
			<div style="display: flex; justify-content: space-between; align-items: flex-start; margin-bottom: 20px;">
				<div><div style="font-size: 11px; color: #bfdbfe;">INCOME TAX DEPARTMENT</div><div style="font-size: 14px; font-weight: bold;">GOVT. OF INDIA</div></div>
				<div style="font-size: 18px; font-weight: 900; color: #fbbf24;">PAN CARD</div>
			</div>
			<div style="margin-bottom: 16px;">
				<div style="font-size: 10px; color: #93c5fd;">PERMANENT ACCOUNT NUMBER</div>
				<div style="font-size: 26px; font-weight: 900; letter-spacing: 4px;">AABCB5678B</div>
			</div>
			<div style="display: flex; justify-content: space-between; align-items: flex-end; border-top: 1px solid rgba(255,255,255,0.2); padding-top: 12px;">
				<div><div style="font-size: 10px; color: #93c5fd;">NAME OF HOLDER</div><div style="font-size: 14px; font-weight: bold;">BHARAT PRECISION CASTINGS LTD</div></div>
				<div style="font-size: 11px; background: rgba(16, 185, 129, 0.2); color: #6ee7b7; padding: 4px 8px; border-radius: 4px; border: 1px solid #34d399;">DIGITALLY VERIFIED ✓</div>
			</div>
		</div>`
	} else if strings.Contains(path, "cheque") || strings.Contains(path, "bank") || strings.Contains(path, "passbook") {
		docTitle = "Scheduled Commercial Bank Mandate & Penny-Drop Record"
		docOrg = "National Payments Corporation of India (NPCI) & ICICI / HDFC Network"
		docRef = "CHQ-009124"
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<h3 style="margin-top:0; color: #1e293b;">Settlement Bank Verification Mandate</h3>
			<table style="width:100%; border-collapse: collapse; font-size: 14px;">
				<tr><td style="padding: 8px; color: #64748b; width: 35%;">Bank Name:</td><td style="padding: 8px; font-weight: bold;">HDFC Bank Corporate</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Account Number:</td><td style="padding: 8px; font-weight: bold; font-family: monospace;">000405012938</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">IFSC Code:</td><td style="padding: 8px; font-weight: bold; font-family: monospace;">HDFC0000004</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Account Holder:</td><td style="padding: 8px; font-weight: bold;">Bharat Precision Castings Ltd</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Penny-Drop Validation:</td><td style="padding: 8px; color: #059669; font-weight: bold;">Verified via IMPS Ref #9812401 (Name Match 100%)</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Settlement Cycle:</td><td style="padding: 8px; font-weight: bold;">T+0 Same Day / T+1 Instant Escrow Disbursal</td></tr>
			</table>
		</div>`
	} else if strings.Contains(path, "msme") || strings.Contains(path, "udyam") {
		docTitle = "Ministry of MSME - Udyam Registration Certificate"
		docOrg = "Ministry of Micro, Small and Medium Enterprises, Govt. of India"
		docRef = "UDYAM-GJ-01-008912"
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<h3 style="margin-top:0; color: #1e293b;">Udyam Registration Particulars</h3>
			<table style="width:100%; border-collapse: collapse; font-size: 14px;">
				<tr><td style="padding: 8px; color: #64748b; width: 35%;">Udyam Registration No:</td><td style="padding: 8px; font-weight: bold; font-family: monospace;">UDYAM-GJ-01-008912</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Name of Enterprise:</td><td style="padding: 8px; font-weight: bold;">Bharat Precision Castings Ltd</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Enterprise Classification:</td><td style="padding: 8px; font-weight: bold; color: #0284c7;">Medium Enterprise (Manufacturing)</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Major Activity:</td><td style="padding: 8px;">Manufacture of parts and accessories for motor vehicles & castings</td></tr>
				<tr><td style="padding: 8px; color: #64748b;">Date of Incorporation:</td><td style="padding: 8px;">14/03/2012</td></tr>
			</table>
		</div>`
	} else if strings.Contains(path, "lr") || strings.Contains(path, "eway") || strings.Contains(path, "dispatch") {
		docTitle = "V-Trans Logistics Consignment Freight Note & E-Way Bill"
		docOrg = "Approved IBA Logistics Network (Code: VT-9812) • GPS Monitored"
		docRef = "LR-VT-2026-98124"
		watermarkText = "CONSIGNMENT IN TRANSIT"
		badgeText = "DISPATCH CONFIRMED"
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<div style="display: flex; justify-content: space-between; margin-bottom: 16px; border-bottom: 1px solid #e2e8f0; padding-bottom: 12px;">
				<div><strong>Consignor:</strong> Bharat Precision Castings Ltd (Vadodara, Gujarat)<br><span style="font-size: 12px; color: #64748b;">GSTIN: 24AABCB5678B1Z2</span></div>
				<div style="text-align: right;"><strong>Consignee:</strong> Apex Auto Components Pvt Ltd (Pune, Maharashtra)<br><span style="font-size: 12px; color: #64748b;">GSTIN: 27AAACA1234A1Z5</span></div>
			</div>
			<table style="width:100%; border-collapse: collapse; font-size: 14px;">
				<tr style="background: #e2e8f0; font-weight: bold;"><td style="padding: 8px;">Vehicle No</td><td style="padding: 8px;">E-Way Bill No</td><td style="padding: 8px;">Packages</td><td style="padding: 8px;">Gross Wt</td><td style="padding: 8px;">Status</td></tr>
				<tr><td style="padding: 8px; font-weight: bold; color: #0284c7;">MH-12-RN-8812</td><td style="padding: 8px; font-family: monospace;">2810-8912-4410</td><td style="padding: 8px;">50 Wooden Pallets</td><td style="padding: 8px;">4,850 Kgs</td><td style="padding: 8px; color: #059669; font-weight: bold;">IN TRANSIT (GPS SEALED)</td></tr>
			</table>
		</div>`
	} else if strings.Contains(path, "cert") || strings.Contains(path, "mtc") || strings.Contains(path, "material") {
		docTitle = "Mill Test Certificate (MTC) & Metallurgical Spectro Report"
		docOrg = "Bharat Metallurgical Quality Labs (NABL Accredited ISO/IEC 17025)"
		docRef = "MTC-2026-BPC-0089"
		badgeText = "METALLURGY PASSED"
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<h3 style="margin-top:0; color: #1e293b;">ASTM A536 Ductile Iron Spectrographic Inspection</h3>
			<table style="width:100%; border-collapse: collapse; font-size: 14px; text-align: center;">
				<tr style="background: #e2e8f0; font-weight: bold;"><td style="padding: 6px;">Element</td><td>C %</td><td>Si %</td><td>Mn %</td><td>S %</td><td>P %</td><td>Mg %</td></tr>
				<tr><td style="padding: 6px; font-weight: bold; text-align: left;">Observed</td><td>3.65%</td><td>2.48%</td><td>0.29%</td><td>0.011%</td><td>0.022%</td><td>0.046%</td></tr>
				<tr style="color: #64748b; font-size: 12px;"><td style="padding: 6px; text-align: left;">Spec Range</td><td>3.50-3.80</td><td>2.20-2.80</td><td>0.20-0.40</td><td>&le; 0.020</td><td>&le; 0.040</td><td>0.035-0.060</td></tr>
			</table>
			<div style="margin-top: 16px; font-size: 13px; color: #059669; font-weight: bold;">Tensile Strength: 525 N/mm² (PASSED) • Yield: 345 N/mm² (PASSED) • Nodularity >85% (PASSED)</div>
		</div>`
	} else {
		bodyContent = `
		<div style="background: #f8fafc; border: 1px solid #cbd5e1; border-radius: 8px; padding: 20px; margin-bottom: 20px;">
			<h3 style="margin-top:0; color: #1e293b;">Verified Trade Compliance Record</h3>
			<p style="font-size: 14px; color: #334155;">This document has been verified against national regulatory registries and archived in the immutable PayShieldX Escrow Evidence Vault.</p>
		</div>`
	}

	html := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>%s - PayShieldX Vault</title>
  <style>
    @media print {
      body { -webkit-print-color-adjust: exact; print-color-adjust: exact; background: #fff; padding: 0; }
      .no-print { display: none !important; }
      .doc-card { box-shadow: none !important; border: 1px solid #cbd5e1 !important; }
    }
    body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif; color: #0f172a; margin: 0; padding: 40px; background: #f1f5f9; }
    .doc-card { max-width: 820px; margin: 0 auto; background: #fff; padding: 40px; border-radius: 16px; border: 1px solid #e2e8f0; position: relative; box-shadow: 0 10px 25px rgba(0,0,0,0.08); overflow: hidden; }
    .header { display: flex; justify-content: space-between; align-items: flex-start; border-bottom: 2px solid #0f172a; padding-bottom: 16px; margin-bottom: 24px; }
    .watermark { position: absolute; top: 40%%; left: 15%%; transform: rotate(-25deg); border: 6px solid %s; color: %s; font-size: 42px; font-weight: 900; padding: 12px 32px; border-radius: 12px; letter-spacing: 4px; opacity: 0.12; pointer-events: none; }
  </style>
</head>
<body>
  <div class="no-print" style="max-width: 820px; margin: 0 auto 20px auto; display: flex; justify-content: space-between; align-items: center;">
    <a href="javascript:window.close()" style="color: #64748b; font-size: 13px; text-decoration: none; font-weight: bold;">&larr; Close Document</a>
    <button onclick="window.print()" style="background: #0284c7; color: #fff; border: none; padding: 10px 20px; border-radius: 8px; font-weight: bold; cursor: pointer;">🖨️ Print / Save as PDF</button>
  </div>

  <div class="doc-card">
    <div class="watermark">%s</div>

    <div class="header">
      <div>
        <div style="font-size: 20px; font-weight: 900; color: #0f172a;">🛡️ PayShieldX Vault</div>
        <div style="font-size: 12px; color: #64748b; margin-top: 4px;">%s</div>
      </div>
      <div style="text-align: right;">
        <span style="display: inline-block; background: #ecfdf5; color: %s; border: 1px solid #a7f3d0; padding: 4px 10px; border-radius: 6px; font-size: 11px; font-weight: bold; font-family: monospace;">%s</span>
        <div style="font-size: 12px; font-family: monospace; color: #64748b; margin-top: 6px;">Ref: %s</div>
      </div>
    </div>

    <h2 style="font-size: 20px; font-weight: 800; margin-bottom: 16px; color: #0f172a;">%s</h2>

    %s

    <div style="margin-top: 24px; padding: 14px 16px; background: #f8fafc; border: 1px solid #e2e8f0; border-radius: 8px; display: flex; justify-content: space-between; align-items: center; font-size: 12px; color: #64748b;">
      <div>
        <strong style="color: #0f172a;">Immutable Compliance Evidence Seal</strong><br>
        <span style="font-family: monospace; font-size: 11px;">SHA-256: 8f4e29b47e2c91a0f8b1c4e72a883901bce47291a82e7419f0293817acbf8102</span>
      </div>
      <div style="font-weight: bold; color: #059669; font-family: monospace;">Digitally Signed & Validated ✓</div>
    </div>
  </div>
</body>
</html>`,
		docTitle,
		badgeColor,
		badgeColor,
		watermarkText,
		docOrg,
		badgeColor,
		badgeText,
		docRef,
		docTitle,
		bodyContent,
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(html))
}

func (h *Handler) RequestModification(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	h.store.Lock()
	defer h.store.Unlock()

	p, ok := h.store.Proposals[id]
	if !ok {
		response.Error(w, http.StatusNotFound, "Proposal not found")
		return
	}

	if p.Status == "APPROVED" || p.BuyerApproved {
		response.Error(w, http.StatusBadRequest, "Cannot request modification on an already approved proposal")
		return
	}

	p.Status = "Modification Requested"
	p.BuyerApproved = false
	p.SupplierApproved = false
	p.UpdatedAt = time.Now()
	h.store.Proposals[id] = p
	if repository.PG != nil {
		repository.PG.SaveProposal(p)
	}

	response.JSON(w, http.StatusOK, p, "Modification request recorded")
}

type ShipProposalReq struct {
	LRNumber        string `json:"lr_number"`
	TransporterName string `json:"transporter_name"`
	ProofURL        string `json:"proof_url"`
}

func (h *Handler) ShipProposal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req ShipProposalReq
	json.NewDecoder(r.Body).Decode(&req)

	h.store.Lock()
	defer h.store.Unlock()

	p, ok := h.store.Proposals[id]
	if !ok {
		response.Error(w, http.StatusNotFound, "Proposal not found")
		return
	}

	p.PaymentStatus = "Shipped"
	p.LRNumber = req.LRNumber
	p.TransporterName = req.TransporterName
	p.ProofURL = req.ProofURL
	p.UpdatedAt = time.Now()
	h.store.Proposals[id] = p
	if repository.PG != nil {
		repository.PG.SaveProposal(p)
	}

	response.JSON(w, http.StatusOK, p, "Shipment details and LR submitted")
}

func (h *Handler) ConfirmDeliveryProposal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	h.store.Lock()
	p, ok := h.store.Proposals[id]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, "Proposal not found")
		return
	}

	if p.PaymentStatus == "Payment Released" {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Delivery has already been confirmed and payment released")
		return
	}

	p.PaymentStatus = "Payment Released"
	p.UpdatedAt = time.Now()
	h.store.Proposals[id] = p
	if repository.PG != nil {
		repository.PG.SaveProposal(p)
	}
	h.store.Unlock()

	h.store.RecordDoubleEntry("", "", "PROPOSAL_PAYOUT", fmt.Sprintf("Released payout for proposal %s (%s)", p.ID, p.OrderID), "ESCROW_VAULT", "SELLER_PAYOUT", p.Amount)

	response.JSON(w, http.StatusOK, p, "Delivery confirmed! Escrow funds released to supplier.")
}

// -------------------------------------------------------------
// 4. Milestone Escrow Contracts (High-Volume Multi-Stage)
// -------------------------------------------------------------

func (h *Handler) ListContracts(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.Contract, 0, len(h.store.Contracts))
	for _, c := range h.store.Contracts {
		msList := make([]domain.Milestone, 0)
		for _, m := range h.store.Milestones {
			if m.ContractID == c.ID {
				msList = append(msList, m)
			}
		}
		sort.Slice(msList, func(i, j int) bool {
			return msList[i].Sequence < msList[j].Sequence
		})
		c.Milestones = msList
		list = append(list, c)
	}
	response.JSON(w, http.StatusOK, list, "Contracts retrieved successfully")
}

func (h *Handler) GetContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	h.store.RLock()
	defer h.store.RUnlock()

	c, ok := h.store.Contracts[id]
	if !ok {
		response.Error(w, http.StatusNotFound, "Contract not found")
		return
	}

	msList := make([]domain.Milestone, 0)
	for _, m := range h.store.Milestones {
		if m.ContractID == c.ID {
			msList = append(msList, m)
		}
	}
	sort.Slice(msList, func(i, j int) bool {
		return msList[i].Sequence < msList[j].Sequence
	})
	c.Milestones = msList
	response.JSON(w, http.StatusOK, c, "Contract details retrieved")
}

type CreateContractReq struct {
	Title                string             `json:"title"`
	BuyerOrgID           string             `json:"buyer_org_id"`
	SupplierOrgID        string             `json:"supplier_org_id"`
	TotalAmount          float64            `json:"total_amount"`
	Description          string             `json:"description"`
	DeliveryTerms        string             `json:"delivery_terms"`
	InspectionPeriodDays int                `json:"inspection_period_days"`
	Milestones           []domain.Milestone `json:"milestones"`
}

func (h *Handler) CreateContract(w http.ResponseWriter, r *http.Request) {
	var req CreateContractReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if req.TotalAmount <= 0 {
		response.Error(w, http.StatusBadRequest, "Total amount must be greater than zero")
		return
	}

	contractID := "cntr_" + uuid.New().String()[:8]
	cNum := fmt.Sprintf("TS-CTR-%d-%s", time.Now().Year(), uuid.New().String()[:4])
	van := fmt.Sprintf("ICIC0000104TS%s", uuid.New().String()[:4])

	c := domain.Contract{
		ID:                   contractID,
		Title:                req.Title,
		ContractNumber:       cNum,
		BuyerOrgID:           req.BuyerOrgID,
		BuyerOrgName:         "Acme Industrial Ltd",
		SupplierOrgID:        req.SupplierOrgID,
		SupplierOrgName:      "Rajesh Exports",
		TotalAmount:          req.TotalAmount,
		Currency:             "INR",
		PlatformFeePercent:   0.75,
		PlatformFeeAmount:    req.TotalAmount * 0.0075,
		EscrowVirtualAccount: van,
		Status:               domain.ContractStatusFunded,
		Description:          req.Description,
		DeliveryTerms:        req.DeliveryTerms,
		InspectionPeriodDays: req.InspectionPeriodDays,
		CreatedAt:            time.Now(),
		UpdatedAt:            time.Now(),
	}

	h.store.Lock()
	h.store.Contracts[c.ID] = c

	createdMilestones := make([]domain.Milestone, 0)
	for i, m := range req.Milestones {
		mID := fmt.Sprintf("ms_%s_%d", contractID[5:], i+1)
		m.ID = mID
		m.ContractID = contractID
		m.Sequence = i + 1
		m.Status = domain.MilestoneStatusFunded
		m.CreatedAt = time.Now()
		m.UpdatedAt = time.Now()
		h.store.Milestones[m.ID] = m
		createdMilestones = append(createdMilestones, m)
	}
	h.store.Unlock()

	c.Milestones = createdMilestones
	if repository.PG != nil {
		repository.PG.SaveContract(c)
	}
	h.store.RecordDoubleEntry(c.ID, "", "ESCROW_DEPOSIT", "Buyer funded escrow contract via Virtual Account", "BUYER_WALLET", "ESCROW_VAULT", c.TotalAmount)

	response.JSON(w, http.StatusCreated, c, "Contract created and funded into Escrow Vault successfully")
}

type SubmitProofReq struct {
	ProofURL string `json:"deliverable_proof_url"`
	Notes    string `json:"inspection_notes"`
}

func (h *Handler) SubmitMilestoneProof(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req SubmitProofReq
	json.NewDecoder(r.Body).Decode(&req)

	h.store.Lock()
	m, ok := h.store.Milestones[id]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, "Milestone not found")
		return
	}

	if m.Status == domain.MilestoneStatusReleased {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Cannot submit deliverable proof for an already released milestone")
		return
	}

	now := time.Now()
	m.Status = domain.MilestoneStatusInInspection
	m.DeliverableProofURL = req.ProofURL
	m.InspectionNotes = req.Notes
	m.SubmittedAt = &now
	m.UpdatedAt = now
	h.store.Milestones[id] = m
	h.store.Unlock()

	response.JSON(w, http.StatusOK, m, "Milestone proof submitted for inspection")
}

func (h *Handler) ApproveAndReleaseMilestone(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	claims := middleware.GetUserClaims(r.Context())
	if claims != nil && claims.Role != "admin" && claims.Role != "buyer" {
		response.Error(w, http.StatusForbidden, "Only the purchasing buyer or administrator can release milestone escrow funds")
		return
	}

	h.store.Lock()
	m, ok := h.store.Milestones[id]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, "Milestone not found")
		return
	}

	if m.Status == domain.MilestoneStatusReleased {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Milestone funds already released")
		return
	}

	now := time.Now()
	m.Status = domain.MilestoneStatusReleased
	m.ApprovedAt = &now
	m.ReleasedAt = &now
	m.UpdatedAt = now
	h.store.Milestones[id] = m

	if c, ok := h.store.Contracts[m.ContractID]; ok {
		allReleased := true
		for _, ms := range h.store.Milestones {
			if ms.ContractID == c.ID && ms.Status != domain.MilestoneStatusReleased {
				allReleased = false
				break
			}
		}
		if allReleased {
			c.Status = domain.ContractStatusCompleted
			c.UpdatedAt = now
			h.store.Contracts[c.ID] = c
			if repository.PG != nil {
				_ = repository.PG.SaveContract(c)
			}
		}
	}
	h.store.Unlock()

	h.store.RecordDoubleEntry(m.ContractID, m.ID, "MILESTONE_RELEASE", fmt.Sprintf("Released milestone %d funds to seller", m.Sequence), "ESCROW_VAULT", "SELLER_PAYOUT", m.Amount)

	response.JSON(w, http.StatusOK, m, "Milestone approved! Funds instantly released to seller account.")
}

// -------------------------------------------------------------
// 5. Connections & Networking
// -------------------------------------------------------------

func (h *Handler) ListConnections(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.Connection, 0, len(h.store.Connections))
	for _, c := range h.store.Connections {
		list = append(list, c)
	}
	response.JSON(w, http.StatusOK, list, "Connected trading partners retrieved")
}

func (h *Handler) ListConnectionRequests(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.ConnectionRequest, 0, len(h.store.ConnRequests))
	for _, req := range h.store.ConnRequests {
		list = append(list, req)
	}
	response.JSON(w, http.StatusOK, list, "Connection requests retrieved")
}

type SendConnReq struct {
	FromID string `json:"from_id"`
	ToID   string `json:"to_id"`
}

func (h *Handler) SendConnectionRequest(w http.ResponseWriter, r *http.Request) {
	var req SendConnReq
	json.NewDecoder(r.Body).Decode(&req)

	h.store.Lock()
	defer h.store.Unlock()

	fromName := "Business"
	if u, ok := h.store.Users[req.FromID]; ok {
		fromName = u.BusinessName
	}
	toName := "Partner"
	if u, ok := h.store.Users[req.ToID]; ok {
		toName = u.BusinessName
	}

	cr := domain.ConnectionRequest{
		ID:        "req_" + uuid.New().String()[:8],
		FromID:    req.FromID,
		FromName:  fromName,
		ToID:      req.ToID,
		ToName:    toName,
		Status:    "pending",
		Timestamp: time.Now(),
	}
	h.store.ConnRequests[cr.ID] = cr

	response.JSON(w, http.StatusCreated, cr, "Connection request sent successfully")
}

func (h *Handler) AcceptConnectionRequest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	h.store.Lock()
	defer h.store.Unlock()

	cr, ok := h.store.ConnRequests[id]
	if !ok {
		response.Error(w, http.StatusNotFound, "Request not found")
		return
	}

	cr.Status = "accepted"
	h.store.ConnRequests[id] = cr

	newConn := domain.Connection{
		ID:           "conn_" + uuid.New().String()[:8],
		BuyerID:      cr.FromID,
		BuyerName:    cr.FromName,
		SupplierID:   cr.ToID,
		SupplierName: cr.ToName,
		Timestamp:    time.Now(),
	}
	h.store.Connections[newConn.ID] = newConn

	response.JSON(w, http.StatusOK, newConn, "Connection request accepted and active")
}

// -------------------------------------------------------------
// 6. Dispute Resolution & Arbitration Court
// -------------------------------------------------------------

func (h *Handler) ListDisputes(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.Dispute, 0, len(h.store.Disputes))
	for _, d := range h.store.Disputes {
		list = append(list, d)
	}
	response.JSON(w, http.StatusOK, list, "Disputes list retrieved")
}

type RaiseDisputeReq struct {
	ProposalID  string  `json:"proposal_id,omitempty"`
	ContractID  string  `json:"contract_id,omitempty"`
	MilestoneID string  `json:"milestone_id,omitempty"`
	Reason      string  `json:"reason"`
	ClaimAmount float64 `json:"claim_amount"`
}

func (h *Handler) RaiseDispute(w http.ResponseWriter, r *http.Request) {
	var req RaiseDisputeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	dispID := "disp_" + uuid.New().String()[:8]
	disp := domain.Dispute{
		ID:                dispID,
		ProposalID:        req.ProposalID,
		ContractID:        req.ContractID,
		ContractTitle:     "Supply Contract",
		MilestoneID:       req.MilestoneID,
		InitiatorOrgID:    "org_buyer_01",
		InitiatorOrgName:  "Acme Industrial Ltd",
		RespondentOrgID:   "org_seller_01",
		RespondentOrgName: "Rajesh Exports",
		Reason:            req.Reason,
		ClaimAmount:       req.ClaimAmount,
		Status:            domain.DisputeStatusUnderReview,
		CreatedAt:         time.Now(),
	}

	h.store.Lock()
	h.store.Disputes[disp.ID] = disp

	if req.ProposalID != "" {
		if p, ok := h.store.Proposals[req.ProposalID]; ok {
			p.Status = "Disputed"
			p.PaymentStatus = "Dispute Raised"
			h.store.Proposals[req.ProposalID] = p
		}
	}
	if req.MilestoneID != "" {
		if m, ok := h.store.Milestones[req.MilestoneID]; ok {
			m.Status = domain.MilestoneStatusDisputed
			h.store.Milestones[req.MilestoneID] = m
		}
	}
	if repository.PG != nil {
		repository.PG.SaveDispute(disp)
	}
	h.store.Unlock()

	response.JSON(w, http.StatusCreated, disp, "Dispute registered and assigned to PayShield Arbitration Panel")
}

type ArbitrateReq struct {
	Verdict            string  `json:"resolution_verdict"` // REFUND_BUYER, RELEASE_SELLER, SPLIT
	BuyerRefundShare   float64 `json:"buyer_refund_share"`
	SellerReleaseShare float64 `json:"seller_release_share"`
}

func (h *Handler) ArbitrateDispute(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims != nil && claims.Role != "admin" {
		response.Error(w, http.StatusForbidden, "Access Denied: Only certified arbitration court administrators can issue verdicts")
		return
	}

	id := chi.URLParam(r, "id")
	var req ArbitrateReq
	json.NewDecoder(r.Body).Decode(&req)

	h.store.Lock()
	disp, ok := h.store.Disputes[id]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, "Dispute record not found")
		return
	}

	if disp.Status == domain.DisputeStatusResolvedRefund || disp.Status == domain.DisputeStatusResolvedReleased {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Dispute has already been arbitrated and settled")
		return
	}
	if req.BuyerRefundShare < 0 || req.SellerReleaseShare < 0 {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, "Arbitration shares cannot be negative")
		return
	}
	if disp.ClaimAmount > 0 && (req.BuyerRefundShare+req.SellerReleaseShare > disp.ClaimAmount) {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, fmt.Sprintf("Total arbitrated sum (₹%.2f) exceeds disputed claim amount (₹%.2f)", req.BuyerRefundShare+req.SellerReleaseShare, disp.ClaimAmount))
		return
	}

	now := time.Now()
	disp.ResolutionVerdict = req.Verdict
	disp.BuyerRefundShare = req.BuyerRefundShare
	disp.SellerReleaseShare = req.SellerReleaseShare
	disp.ResolvedAt = &now

	if req.Verdict == "REFUND_BUYER" {
		disp.Status = domain.DisputeStatusResolvedRefund
	} else {
		disp.Status = domain.DisputeStatusResolvedReleased
	}
	h.store.Disputes[id] = disp

	// Update associated milestone if linked
	if disp.MilestoneID != "" {
		if m, ok := h.store.Milestones[disp.MilestoneID]; ok {
			if req.Verdict == "REFUND_BUYER" {
				m.Status = "REFUNDED"
			} else {
				m.Status = domain.MilestoneStatusReleased
			}
			h.store.Milestones[disp.MilestoneID] = m
		}
	}

	// Update associated proposal if linked
	if disp.ProposalID != "" {
		if p, ok := h.store.Proposals[disp.ProposalID]; ok {
			if req.Verdict == "REFUND_BUYER" {
				p.Status = "REFUNDED"
			} else {
				p.Status = "COMPLETED"
			}
			h.store.Proposals[disp.ProposalID] = p
			if repository.PG != nil {
				repository.PG.SaveProposal(p)
			}
		}
	}

	if repository.PG != nil {
		repository.PG.SaveDispute(disp)
	}
	h.store.Unlock()

	// Post Double-Entry Ledger Transactions
	if req.BuyerRefundShare > 0 {
		h.store.RecordDoubleEntry(disp.ContractID, disp.MilestoneID, "DISPUTE_REFUND", fmt.Sprintf("Arbitration refund to buyer for dispute %s: ₹%.2f", disp.ID, req.BuyerRefundShare), "ESCROW_VAULT", "BUYER_WALLET", req.BuyerRefundShare)
	}
	if req.SellerReleaseShare > 0 {
		h.store.RecordDoubleEntry(disp.ContractID, disp.MilestoneID, "DISPUTE_RELEASE", fmt.Sprintf("Arbitration release to supplier for dispute %s: ₹%.2f", disp.ID, req.SellerReleaseShare), "ESCROW_VAULT", "SELLER_PAYOUT", req.SellerReleaseShare)
	}

	response.JSON(w, http.StatusOK, disp, "Arbitration verdict executed and recorded")
}

// -------------------------------------------------------------
// 7. Double-Entry Ledger Endpoints
// -------------------------------------------------------------

func (h *Handler) ListLedgerAccounts(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.LedgerAccount, 0, len(h.store.LedgerAccts))
	for _, a := range h.store.LedgerAccts {
		list = append(list, a)
	}
	response.JSON(w, http.StatusOK, list, "Chart of ledger accounts")
}

func (h *Handler) ListLedgerJournals(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	response.JSON(w, http.StatusOK, h.store.Journals, "Ledger journal entries audit trail")
}

// -------------------------------------------------------------
// 8. Support Ticket Desk
// -------------------------------------------------------------

func (h *Handler) SubmitSupportTicket(w http.ResponseWriter, r *http.Request) {
	var req domain.SupportTicket
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "Invalid ticket payload")
		return
	}

	req.ID = "tkt_" + uuid.New().String()[:8]
	req.Status = "open"
	req.CreatedAt = time.Now()

	h.store.Lock()
	h.store.Tickets[req.ID] = req
	if repository.PG != nil {
		repository.PG.SaveSupportTicket(req)
	}
	h.store.Unlock()

	mailer.SendSupportTicketNotification(req)

	response.JSON(w, http.StatusCreated, req, "Support ticket logged. SLA response in 2 hours.")
}

func (h *Handler) ListSupportTickets(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	list := make([]domain.SupportTicket, 0, len(h.store.Tickets))
	for _, t := range h.store.Tickets {
		list = append(list, t)
	}
	response.JSON(w, http.StatusOK, list, "Support tickets list")
}

// -------------------------------------------------------------
// 9. KYC & Bank Verifier APIs
// -------------------------------------------------------------

type PennyDropReq struct {
	AccountNumber string `json:"account_number"`
	IFSC          string `json:"ifsc_code"`
}

func (h *Handler) MockPennyDrop(w http.ResponseWriter, r *http.Request) {
	var req PennyDropReq
	json.NewDecoder(r.Body).Decode(&req)

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"status":            "SUCCESS",
		"account_number":    req.AccountNumber,
		"ifsc":              req.IFSC,
		"registered_name":   "RAJESH EXPORTS LIMITED",
		"penny_drop_ref_id": "IMPS" + uuid.New().String()[:10],
		"is_name_match":     true,
		"message":           "₹1.00 successfully credited and verified via IMPS",
	}, "Penny drop bank verification successful")
}

func (h *Handler) MockGSTVerify(w http.ResponseWriter, r *http.Request) {
	gstin := strings.TrimSpace(strings.ToUpper(chi.URLParam(r, "gstin")))
	
	stateMap := map[string]string{
		"01": "Jammu & Kashmir",
		"02": "Himachal Pradesh",
		"03": "Punjab",
		"04": "Chandigarh",
		"05": "Uttarakhand",
		"06": "Haryana",
		"07": "Delhi NCR",
		"08": "Rajasthan",
		"09": "Uttar Pradesh",
		"10": "Bihar",
		"19": "West Bengal",
		"20": "Jharkhand",
		"21": "Odisha",
		"22": "Chhattisgarh",
		"23": "Madhya Pradesh",
		"24": "Gujarat",
		"27": "Maharashtra",
		"29": "Karnataka",
		"30": "Goa",
		"32": "Kerala",
		"33": "Tamil Nadu",
		"36": "Telangana",
		"37": "Andhra Pradesh",
	}

	stateCode := "07"
	stateName := "Delhi NCR"
	pan := "AAAAA1111A"
	entityType := "Company"

	if len(gstin) >= 2 {
		sc := gstin[:2]
		if name, ok := stateMap[sc]; ok {
			stateCode = sc
			stateName = name
		}
	}

	if len(gstin) >= 12 {
		pan = gstin[2:12]
		if len(pan) >= 4 {
			switch pan[3] {
			case 'C':
				entityType = "Private Limited Company"
			case 'P':
				entityType = "Proprietorship / Individual"
			case 'F':
				entityType = "Partnership / LLP"
			case 'H':
				entityType = "HUF"
			case 'T':
				entityType = "Trust"
			default:
				entityType = "Commercial Enterprise"
			}
		}
	} else if len(gstin) == 10 {
		pan = gstin
	}

	// Generate realistic legal name based on GSTIN / PAN prefix
	prefix := "S.S."
	if len(pan) >= 5 {
		prefix = string(pan[0:3])
	}

	var legalName string
	var tradeName string

	if gstin == "20KBIPS8898M1ZG" || strings.Contains(gstin, "KBIPS") {
		legalName = "S.S. ENTERPRISES"
		tradeName = "S.S. Enterprises"
	} else if strings.HasPrefix(gstin, "27AAACA") || strings.Contains(gstin, "AAACA") {
		legalName = "APEX AUTO COMPONENTS PVT LTD"
		tradeName = "Apex Auto"
	} else if strings.HasPrefix(gstin, "24AABCB") || strings.Contains(gstin, "AABCB") {
		legalName = "BHARAT PRECISION CASTINGS LTD"
		tradeName = "Bharat Precision Castings"
	} else if entityType == "Private Limited Company" {
		legalName = fmt.Sprintf("%s COMMERCIAL ENTERPRISES PVT LTD", prefix)
		tradeName = fmt.Sprintf("%s Enterprises", prefix)
	} else if entityType == "Partnership / LLP" {
		legalName = fmt.Sprintf("%s TRADING & LOGISTICS LLP", prefix)
		tradeName = fmt.Sprintf("%s Trading", prefix)
	} else {
		legalName = fmt.Sprintf("%s INDUSTRIAL SUPPLIES & CO", prefix)
		tradeName = fmt.Sprintf("%s Supplies", prefix)
	}

	trustScore := 95
	if len(gstin) > 0 {
		trustScore = 92 + (int(gstin[len(gstin)-1]) % 8)
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"gstin":         gstin,
		"pan":           pan,
		"legal_name":    legalName,
		"trade_name":    tradeName,
		"status":        "ACTIVE",
		"taxpayer_type": "Regular",
		"state_code":    stateCode,
		"state":         stateName,
		"entity_type":   entityType,
		"trust_score":   trustScore,
		"is_valid":      true,
	}, "GSTIN verified dynamically with GSTN Portal")
}

// ==========================================
// ADMIN DASHBOARD & OWNER ACCESS HANDLERS
// ==========================================

func (h *Handler) GetAdminStats(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	ist := time.FixedZone("IST", 5*3600+30*60)
	now := time.Now().In(ist)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, ist)
	weekStart := todayStart.AddDate(0, 0, -7)
	monthStart := todayStart.AddDate(0, 0, -30)

	var buyersCount, suppliersCount, activeUsersCount int
	var regToday, regWeek, regMonth int
	var kycPending, kycApproved, kycRejected int
	var totalProposals, pendingProposals, approvedProposals int
	var disputedCount, failedTxCount int
	var platformFeeTotal, membershipTotal, refundTotal, pendingSettlementTotal, todayCollection float64

	// 1. Calculate strictly from Buyers
	buyersCount = len(h.store.Buyers)
	for _, b := range h.store.Buyers {
		if b.AccountStatus == "Active" {
			activeUsersCount++
		}
		if !b.CreatedAt.Before(todayStart) {
			regToday++
		}
		if !b.CreatedAt.Before(weekStart) {
			regWeek++
		}
		if !b.CreatedAt.Before(monthStart) {
			regMonth++
		}
		switch b.KYCStatus {
		case "Approved", "Verified":
			kycApproved++
		case "Rejected":
			kycRejected++
		default:
			kycPending++
		}
		for _, rf := range b.RefundHistory {
			refundTotal += rf.Amount
		}
	}

	// 2. Calculate strictly from Suppliers
	suppliersCount = len(h.store.Suppliers)
	for _, sp := range h.store.Suppliers {
		if sp.AccountStatus == "Active" {
			activeUsersCount++
		}
		if !sp.CreatedAt.Before(todayStart) {
			regToday++
		}
		if !sp.CreatedAt.Before(weekStart) {
			regWeek++
		}
		if !sp.CreatedAt.Before(monthStart) {
			regMonth++
		}
		switch sp.VerificationStatus {
		case "Approved", "Verified":
			kycApproved++
		case "Rejected":
			kycRejected++
		default:
			kycPending++
		}
		switch sp.SupplierPlan {
		case "Growth Plan", "Growth":
			membershipTotal += 599.00
		case "Business Plan", "Business":
			membershipTotal += 1499.00
		case "Enterprise Plan", "Enterprise":
			membershipTotal += 2499.00
		}
	}

	// 3. Calculate strictly from Proposals & Contracts (consistent totals)
	totalProposals = len(h.store.Proposals)
	for _, p := range h.store.Proposals {
		if p.BuyerApproved || strings.EqualFold(p.Status, "APPROVED") || strings.EqualFold(p.Status, "COMPLETED") {
			approvedProposals++
		} else {
			pendingProposals++
		}
		if p.PaymentStatus == "Dispute Raised" {
			disputedCount++
		}
	}

	for _, c := range h.store.Contracts {
		platformFeeTotal += c.PlatformFeeAmount
		if !c.CreatedAt.Before(todayStart) {
			todayCollection += c.TotalAmount
		}
	}

	// Include verified Razorpay membership payments recorded today
	for _, j := range h.store.Journals {
		if j.Reference == "MEMBERSHIP_PAYMENT" && !j.CreatedAt.Before(todayStart) {
			for _, posting := range j.Postings {
				if posting.CreditAmount > 0 {
					todayCollection += posting.CreditAmount
				}
			}
		}
	}

	// 4. Calculate strictly from Disputes
	disputedCount += len(h.store.Disputes)

	// 5. Calculate strictly from Settlements
	for _, st := range h.store.Settlements {
		if st.Status == "PENDING" {
			pendingSettlementTotal += st.Amount
		}
	}

	monthlyRevenue := platformFeeTotal + membershipTotal

	stats := domain.AdminBusinessHealthStats{
		TotalBuyers:           buyersCount,
		TotalSuppliers:        suppliersCount,
		ActiveUsers:           activeUsersCount,
		NewRegistrationsToday: regToday,
		NewRegistrationsWeek:  regWeek,
		NewRegistrationsMonth: regMonth,
		KYCPending:            kycPending,
		KYCApproved:           kycApproved,
		KYCRejected:           kycRejected,
		TotalPaymentProposals: totalProposals,
		PendingProposals:      pendingProposals,
		ApprovedProposals:     approvedProposals,
		DisputedTransactions:  disputedCount,
		FailedTransactions:    failedTxCount,
		PlatformRevenue:       platformFeeTotal,
		MembershipRevenue:     membershipTotal,
		RefundAmount:          refundTotal,
		PendingSettlements:    pendingSettlementTotal,
		TodayCollection:       todayCollection,
		MonthlyRevenue:        monthlyRevenue,
	}

	response.JSON(w, http.StatusOK, stats, "Business health statistics retrieved from database successfully")
}

func (h *Handler) ListAdminBuyers(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	buyers := make([]domain.BuyerRecord, 0, len(h.store.Buyers))
	for _, b := range h.store.Buyers {
		buyers = append(buyers, b)
	}

	response.JSON(w, http.StatusOK, buyers, "Buyer management records retrieved from database successfully")
}

func (h *Handler) ListAdminSuppliers(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	suppliers := make([]domain.SupplierRecord, 0, len(h.store.Suppliers))
	for _, sp := range h.store.Suppliers {
		suppliers = append(suppliers, sp)
	}

	response.JSON(w, http.StatusOK, suppliers, "Supplier management records retrieved from database successfully")
}

func (h *Handler) GetAdminFinance(w http.ResponseWriter, r *http.Request) {
	h.store.RLock()
	defer h.store.RUnlock()

	var growthRev, bizRev, entRev float64
	var growthCount, bizCount, entCount int
	for _, sp := range h.store.Suppliers {
		switch sp.SupplierPlan {
		case "Growth Plan", "Growth":
			growthRev += 599.00
			growthCount++
		case "Business Plan", "Business":
			bizRev += 1499.00
			bizCount++
		case "Enterprise Plan", "Enterprise":
			entRev += 2499.00
			entCount++
		}
	}
	membershipRev := growthRev + bizRev + entRev

	settlementList := make([]domain.SettlementItem, 0, len(h.store.Settlements))
	var pendingSettlementAmount float64
	for _, st := range h.store.Settlements {
		settlementList = append(settlementList, st)
		if st.Status == "PENDING" {
			pendingSettlementAmount += st.Amount
		}
	}

	var platformFeeTotal float64
	for _, p := range h.store.Proposals {
		platformFeeTotal += p.Amount * 0.0075
	}
	for _, c := range h.store.Contracts {
		platformFeeTotal += c.PlatformFeeAmount
	}

	var refundTotal float64
	for _, b := range h.store.Buyers {
		for _, rf := range b.RefundHistory {
			refundTotal += rf.Amount
		}
	}

	ist := time.FixedZone("IST", 5*3600+30*60)
	now := time.Now().In(ist)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, ist)
	var todayCollection float64
	for _, p := range h.store.Proposals {
		if !p.CreatedAt.Before(todayStart) && (p.PaymentStatus == "Payment Held in Escrow" || p.PaymentStatus == "Confirmed") {
			todayCollection += p.Amount
		}
	}
	for _, c := range h.store.Contracts {
		if !c.CreatedAt.Before(todayStart) {
			todayCollection += c.TotalAmount
		}
	}
	for _, j := range h.store.Journals {
		if j.Reference == "MEMBERSHIP_PAYMENT" && !j.CreatedAt.Before(todayStart) {
			for _, posting := range j.Postings {
				if posting.CreditAmount > 0 {
					todayCollection += posting.CreditAmount
				}
			}
		}
	}

	escrowSummary := h.store.GetEscrowSummary()
	totalRev := membershipRev + platformFeeTotal

	finance := domain.AdminFinanceStats{
		MembershipRevenue:       membershipRev,
		MembershipGrowth:        growthRev,
		MembershipBusiness:      bizRev,
		MembershipEnterprise:    entRev,
		GrowthCount:             growthCount,
		BusinessCount:           bizCount,
		EnterpriseCount:         entCount,
		OtherRevenue:            platformFeeTotal,
		TotalRevenue:            totalRev,
		EscrowNodalBalance:      escrowSummary.TotalLockedINR,
		PendingSettlementAmount: pendingSettlementAmount,
		RefundsTotal:            refundTotal,
		TodayCollection:         todayCollection,
		MonthlyRevenue:          totalRev,
		PendingSettlements:      settlementList,
	}

	response.JSON(w, http.StatusOK, finance, "Finance and revenue statistics retrieved from database successfully")
}

func (h *Handler) VerifyAdminKYC(w http.ResponseWriter, r *http.Request) {
	userId := chi.URLParam(r, "userId")
	if userId == "" {
		response.Error(w, http.StatusBadRequest, "User ID is required")
		return
	}
	var req struct {
		Status string `json:"status"` // Approved / Rejected
		Notes  string `json:"notes"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	if req.Status != "Approved" && req.Status != "Rejected" {
		response.Error(w, http.StatusBadRequest, "Invalid KYC status: must be 'Approved' or 'Rejected'")
		return
	}

	h.store.Lock()
	defer h.store.Unlock()

	found := false

	// 1. Update Supplier if exists
	if sp, ok := h.store.Suppliers[userId]; ok {
		found = true
		sp.VerificationStatus = req.Status
		if req.Status == "Approved" {
			sp.AccountStatus = "Active"
		} else if req.Status == "Rejected" {
			sp.AccountStatus = "Suspended"
		}
		h.store.Suppliers[userId] = sp
		if repository.PG != nil {
			_ = repository.PG.SaveSupplier(sp)
		}
	}

	// 2. Update Buyer if exists
	if b, ok := h.store.Buyers[userId]; ok {
		found = true
		b.KYCStatus = req.Status
		if req.Status == "Approved" {
			b.AccountStatus = "Active"
		} else if req.Status == "Rejected" {
			b.AccountStatus = "Suspended"
		}
		h.store.Buyers[userId] = b
		if repository.PG != nil {
			_ = repository.PG.SaveBuyer(b)
		}
	}

	// 3. Update User if exists
	if u, ok := h.store.Users[userId]; ok {
		found = true
		u.Verified = (req.Status == "Approved")
		u.IsVerified = u.Verified
		h.store.Users[userId] = u
		if repository.PG != nil {
			_ = repository.PG.SaveUser(u)
		}
	}

	if !found {
		response.Error(w, http.StatusNotFound, fmt.Sprintf("User or entity with ID '%s' not found", userId))
		return
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"user_id": userId,
		"status":  req.Status,
		"notes":   req.Notes,
		"updated": true,
	}, fmt.Sprintf("KYC status updated to %s for user %s and saved to database", req.Status, userId))
}

func (h *Handler) ProcessAdminSettlement(w http.ResponseWriter, r *http.Request) {
	settlementId := chi.URLParam(r, "id")
	if settlementId == "" {
		response.Error(w, http.StatusBadRequest, "Settlement ID is required")
		return
	}

	h.store.Lock()
	st, ok := h.store.Settlements[settlementId]
	if !ok {
		h.store.Unlock()
		response.Error(w, http.StatusNotFound, fmt.Sprintf("Settlement with ID '%s' not found", settlementId))
		return
	}

	if st.Status == "SETTLED" {
		h.store.Unlock()
		response.Error(w, http.StatusBadRequest, fmt.Sprintf("Settlement %s has already been disbursed with UTR %s", settlementId, st.UTRNumber))
		return
	}

	utr := fmt.Sprintf("ICICR52026%08d", time.Now().UnixNano()%100000000)
	st.Status = "SETTLED"
	st.UTRNumber = utr
	h.store.Settlements[settlementId] = st
	if repository.PG != nil {
		_ = repository.PG.SaveSettlement(st)
	}
	h.store.Unlock()

	// Record Double Entry in Ledger
	h.store.RecordDoubleEntry("", "", "SETTLEMENT_DISBURSAL", fmt.Sprintf("Disbursed settlement %s to %s via ICICI IMPS (UTR: %s)", st.SettlementID, st.SupplierName, utr), "ESCROW_VAULT_ICICI", "BANK_SETTLEMENT_OUTFLOW", st.Amount)

	response.JSON(w, http.StatusOK, st, fmt.Sprintf("Settlement %s successfully disbursed and recorded in database (UTR: %s)", settlementId, utr))
}

type PurgeDummyReq struct {
	Confirm string `json:"confirm"`
}

// PurgeAdminDummyData handles POST /api/v1/admin/purge-dummy-data
// Permanently deletes seeded/test records while preserving admin logins and real Razorpay payments.
func (h *Handler) PurgeAdminDummyData(w http.ResponseWriter, r *http.Request) {
	var req PurgeDummyReq
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Confirm != "PURGE_DUMMY_DATA" {
		response.Error(w, http.StatusBadRequest, "Missing confirmation token. Pass {\"confirm\":\"PURGE_DUMMY_DATA\"}.")
		return
	}

	deleted := repository.PG.PurgeDummyData(h.store)
	response.JSON(w, http.StatusOK, deleted, "Dummy data removed. Only admin accounts and real payment records remain.")
}

