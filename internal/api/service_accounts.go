// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// ServiceAccountBody is a service account as the admin's list and the detail page show it (D-21). A service
// account has no password and cannot sign in: it holds tokens and nothing else.
type ServiceAccountBody struct {
	ID               string `json:"id" doc:"The service account's ID"`
	Name             string `json:"name" doc:"The lower-cased name. It shares the username namespace with people and never changes"`
	Description      string `json:"description" doc:"What the account is for; empty when none was set. At most 200 characters"`
	Status           string `json:"status" enum:"active,disabled" doc:"Disabled accounts refuse every token and cannot be given a new one"`
	TeamCount        int    `json:"teamCount" doc:"How many teams the account belongs to"`
	LiveTokens       int    `json:"liveTokens" doc:"How many of its tokens are unrevoked and unexpired now"`
	CreatedBy        string `json:"createdBy" doc:"The username of the admin who created the account; empty when that user cannot be found"`
	CreatedByDeleted bool   `json:"createdByDeleted" doc:"True when that admin has since been deleted"`
	CreatedAt        string `json:"createdAt" format:"date-time" doc:"When the account was created"`
}

// ServiceAccountDetailBody is one service account for its page. UpdatedAt is the version a description edit is
// based on.
type ServiceAccountDetailBody struct {
	ServiceAccountBody
	UpdatedAt string        `json:"updatedAt" format:"date-time" doc:"The version of the account a description save is based on; send it back unchanged to PATCH"`
	Teams     []TeamRefBody `json:"teams" doc:"The teams the account belongs to, sorted by name"`
}

// ServiceAccountListBody is the list of service accounts.
type ServiceAccountListBody struct {
	Items []ServiceAccountBody `json:"items" doc:"Every live service account sorted by name; empty when there are none"`
}

// ServiceAccountListOutput wraps ServiceAccountListBody for huma.
type ServiceAccountListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ServiceAccountListBody
}

// ServiceAccountOutput wraps ServiceAccountBody for huma.
type ServiceAccountOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ServiceAccountBody
}

// ServiceAccountDetailOutput wraps ServiceAccountDetailBody for huma.
type ServiceAccountDetailOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ServiceAccountDetailBody
}

// CreateServiceAccountInput is a new service account.
type CreateServiceAccountInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Name        string `json:"name" maxLength:"64" doc:"3 to 32 characters from a-z, 0-9, dot, dash and underscore; stored lower-case. It shares the username namespace with people"`
		Description string `json:"description,omitempty" maxLength:"1024" doc:"Optional; at most 200 characters"`
	}
}

// ServiceAccountIDInput names one service account in the path, with the caller's origin for the audit entry.
type ServiceAccountIDInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" doc:"The service account's ID"`
}

// UpdateServiceAccountInput is an admin's edit of a service account's description. The name is not a field: it
// never changes.
type UpdateServiceAccountInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" doc:"The service account's ID"`
	Body      struct {
		Description string    `json:"description" maxLength:"1024" doc:"What the account is for; at most 200 characters. Send an empty string to clear it"`
		UpdatedAt   time.Time `json:"updatedAt" format:"date-time" doc:"The updatedAt of the account this edit is based on. If the account changed since, the answer is 409 stale_change"`
	}
}

func serviceAccountBodyOf(a access.ServiceAccount) ServiceAccountBody {
	return ServiceAccountBody{
		ID: a.ID, Name: a.Name, Description: a.Description, Status: a.Status,
		TeamCount: a.TeamCount, LiveTokens: a.LiveTokens,
		CreatedBy: a.CreatedBy, CreatedByDeleted: a.CreatorDeleted,
		CreatedAt: a.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// serviceAccountFieldProblems turns the validation errors of a service account submission into one 422
// validation_failed that names every field at fault, with a stable code. The name is reported on body.name
// with the code a username has, since the two share a namespace.
func serviceAccountFieldProblems(err error) error {
	var problems []*huma.ErrorDetail
	if errors.Is(err, access.ErrInvalidUsername) {
		problems = append(problems, &huma.ErrorDetail{Location: "body.name", Message: codeInvalidUsername})
	}
	if errors.Is(err, access.ErrDescriptionTooLong) {
		problems = append(problems, &huma.ErrorDetail{Location: "body.description", Message: codeDescriptionTooLong})
	}
	return &huma.ErrorModel{
		Type:   problemValidationFailed,
		Title:  http.StatusText(http.StatusUnprocessableEntity),
		Status: http.StatusUnprocessableEntity,
		Detail: "validation failed",
		Errors: problems,
	}
}

// serviceAccountError answers the errors the service account routes share.
func serviceAccountError(d AccessDeps, op string, err error) error {
	switch {
	case errors.Is(err, access.ErrNotFound):
		return httpx.Problem(http.StatusNotFound, problemServiceAccountNotFound, "That service account doesn't exist.")
	case errors.Is(err, access.ErrStaleChange):
		return httpx.Problem(http.StatusConflict, problemStaleChange,
			"This changed while you were looking at it. Reload the page and try again.")
	case errors.Is(err, access.ErrInvalidUsername), errors.Is(err, access.ErrDescriptionTooLong):
		return serviceAccountFieldProblems(err)
	}
	d.Log.Error(op+" failed", "error", err)
	return huma.Error500InternalServerError("internal error")
}

// serviceAccountManage is the requirement every service-account route shares, the token routes included: users.manage
// at the instance, which only an instance admin holds, and never a token (D-04, D-18, AM-03).
func serviceAccountManage() rbac.Requirement {
	return rbac.Requirement{Perm: rbac.PermUsersManage, Scope: rbac.ScopeGlobal}.
		SessionOnlyForTokens("service accounts are managed by a signed-in instance admin (D-04, D-18)")
}

// registerServiceAccounts registers the routes that manage service accounts. They need users.manage, which only
// an instance admin holds (D-04), and a token never reaches them (D-18, AM-03).
func registerServiceAccounts(r *httpx.Router, d AccessDeps) {
	manage := serviceAccountManage()

	registerServiceAccountTokens(r, d)

	httpx.Register(r, huma.Operation{
		OperationID: "listServiceAccounts",
		Method:      http.MethodGet,
		Path:        "/api/service-accounts",
		Summary:     "List service accounts",
		Description: "Every live service account sorted by name, never a person. A service account cannot sign in and has " +
			"no password: it holds tokens. Each row says whether it is active or disabled, how many teams it is in and " +
			"how many tokens are live. Instance admins only, and never with a token.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, _ *struct{}) (*ServiceAccountListOutput, error) {
		accounts, err := d.Access.ListServiceAccounts(ctx)
		if err != nil {
			return nil, serviceAccountError(d, "list service accounts", err)
		}
		out := &ServiceAccountListOutput{CacheControl: "no-store", Body: ServiceAccountListBody{Items: make([]ServiceAccountBody, 0, len(accounts))}}
		for _, a := range accounts {
			out.Body.Items = append(out.Body.Items, serviceAccountBodyOf(a))
		}
		return out, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "createServiceAccount",
		Method:        http.MethodPost,
		Path:          "/api/service-accounts",
		Summary:       "Create a service account",
		DefaultStatus: http.StatusCreated,
		Description: "A service account is a name for automation: it has no password, no sign-in and no link, only tokens " +
			"that are minted for it afterwards. Its name shares the username namespace with people. An invalid name " +
			"answers 422 on body.name (invalid_username), a description over 200 characters 422 on body.description " +
			"(description_too_long), a name in use 409 username_taken and the name of a deleted user 409 username_reserved.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *CreateServiceAccountInput) (*ServiceAccountOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		u, err := d.Access.CreateServiceAccount(ctx, p.AuditActor(), access.CreateServiceAccountInput{
			Name: in.Body.Name, Description: in.Body.Description,
			IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
		})
		switch {
		case errors.Is(err, access.ErrUsernameReserved):
			return nil, httpx.Problem(http.StatusConflict, problemUsernameReserved, "That name belonged to a deleted user and stays reserved.")
		case errors.Is(err, access.ErrUsernameTaken):
			return nil, httpx.Problem(http.StatusConflict, problemUsernameTaken, "That name is already taken.")
		case err != nil:
			return nil, serviceAccountError(d, "create service account", err)
		}
		a, err := d.Access.GetServiceAccount(ctx, u.ID)
		if err != nil {
			return nil, serviceAccountError(d, "read service account", err)
		}
		return &ServiceAccountOutput{CacheControl: "no-store", Body: serviceAccountBodyOf(a.ServiceAccount)}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getServiceAccount",
		Method:      http.MethodGet,
		Path:        "/api/service-accounts/{id}",
		Summary:     "Read one service account",
		Description: "The account as its page shows it, with the teams it belongs to and the version a description edit is " +
			"based on. A person's ID, an unknown ID and a deleted account answer 404 service_account_not_found.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *ServiceAccountIDInput) (*ServiceAccountDetailOutput, error) {
		return readServiceAccount(ctx, d, in.ID)
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateServiceAccount",
		Method:      http.MethodPatch,
		Path:        "/api/service-accounts/{id}",
		Summary:     "Edit a service account's description",
		Description: "Send the description with the updatedAt you read. If the account changed since, nothing is saved and " +
			"the answer is 409 stale_change. The name can never be changed. A description over 200 characters answers 422 " +
			"on body.description (description_too_long). Saving what is already there changes nothing.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *UpdateServiceAccountInput) (*ServiceAccountDetailOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Access.UpdateServiceAccountDescription(ctx, p.AuditActor(), in.ID, in.Body.Description, in.Body.UpdatedAt,
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, serviceAccountError(d, "update service account", err)
		}
		return readServiceAccount(ctx, d, in.ID)
	})

	httpx.Register(r, huma.Operation{
		OperationID: "disableServiceAccount",
		Method:      http.MethodPost,
		Path:        "/api/service-accounts/{id}/disable",
		Summary:     "Disable a service account",
		Description: "Every token of the account stops working at once and no new one can be made for it. Its grants and team " +
			"memberships are kept. Answers the account as it now is. Disabling a disabled account changes nothing.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *ServiceAccountIDInput) (*ServiceAccountDetailOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Access.DisableUser(ctx, p.AuditActor(), in.ID,
			access.ForServiceAccount(), access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, serviceAccountError(d, "disable service account", err)
		}
		return readServiceAccount(ctx, d, in.ID)
	})

	httpx.Register(r, huma.Operation{
		OperationID: "enableServiceAccount",
		Method:      http.MethodPost,
		Path:        "/api/service-accounts/{id}/enable",
		Summary:     "Enable a service account",
		Description: "Lets a disabled account's tokens work again. Answers the account as it now is. Enabling an enabled " +
			"account changes nothing.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *ServiceAccountIDInput) (*ServiceAccountDetailOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Access.EnableUser(ctx, p.AuditActor(), in.ID,
			access.ForServiceAccount(), access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, serviceAccountError(d, "enable service account", err)
		}
		return readServiceAccount(ctx, d, in.ID)
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "deleteServiceAccount",
		Method:        http.MethodDelete,
		Path:          "/api/service-accounts/{id}",
		Summary:       "Delete a service account",
		DefaultStatus: http.StatusNoContent,
		Description: "Cannot be undone: its live tokens are revoked, and its grants and team memberships are removed, in one " +
			"step. Its name stays reserved. A service account that is already deleted, and a person's ID, answer 404 " +
			"service_account_not_found.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *ServiceAccountIDInput) (*struct{}, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Access.DeleteUser(ctx, p.AuditActor(), in.ID,
			access.ForServiceAccount(), access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, serviceAccountError(d, "delete service account", err)
		}
		return nil, nil
	})
}

// readServiceAccount answers a route with the account as it is after the change, so the page can show the new
// state without a second request.
func readServiceAccount(ctx context.Context, d AccessDeps, id string) (*ServiceAccountDetailOutput, error) {
	a, err := d.Access.GetServiceAccount(ctx, id)
	if err != nil {
		return nil, serviceAccountError(d, "read service account", err)
	}
	b := ServiceAccountDetailBody{
		ServiceAccountBody: serviceAccountBodyOf(a.ServiceAccount),
		UpdatedAt:          a.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Teams:              make([]TeamRefBody, 0, len(a.Teams)),
	}
	for _, t := range a.Teams {
		b.Teams = append(b.Teams, TeamRefBody{ID: t.ID, Name: t.Name})
	}
	return &ServiceAccountDetailOutput{CacheControl: "no-store", Body: b}, nil
}
