// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"

	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

// UserInfo carries the resolved caller. IsAdmin — set when the caller was resolved
// through the admin Cognito pool — is the only privilege field any authorisation
// decision reads. IsSuperAdmin mirrors the pool's `custom:super_admin` attribute so
// the flag survives on existing accounts, but nothing authorises on it.
type UserInfo struct {
	Email               string `json:"email,omitempty"`
	EmailVerified       bool   `json:"email_verified,omitempty"`
	PhoneNumber         string `json:"phone_number,omitempty"`
	PhoneNumberVerified bool   `json:"phone_number_verified,omitempty"`
	CognitoUsername     string `json:"cognito_username,omitempty"`
	UserID              string `json:"user_id,omitempty"`
	IsSuperAdmin        bool   `json:"is_super_admin"`
	IsAdmin             bool   `json:"is_admin"`
	Sub                 string `json:"sub,omitempty"`

	Name    string `json:"name,omitempty"`
	Locale  string `json:"locale,omitempty"`
	Picture string `json:"picture,omitempty"`
}

// JSON tags are the OAuth 2.0 token-response names (RFC 6749 §5.1); id_token is
// omitempty since it is present only when openid is in scope.
type UserTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	// RFC 6749 s5.1: the granted scope, which a client cannot otherwise see when it was narrowed from the request.
	Scope              string `json:"scope,omitempty"`
	MustChangePassword bool   `json:"must_change_password,omitempty"`
}

// storeUserDetails resolves emailOrPhone to an internal user id (reusing an existing
// one, else minting), stamps it on the rmng context, and creates the user-details row
// for the given provider if the user is new. Returns the user id and whether it existed.
// Shared by the Cognito and OAuth services; the Cognito service additionally syncs the
// id onto its Cognito user.

// IsUserNotExistsError checks if an error indicates that a user does not exist
func IsUserNotExistsError(err error) bool {
	if err == nil {
		return false
	}
	var userNotFound *types.UserNotFoundException
	var resourceNotFound *types.ResourceNotFoundException
	if errors.As(err, &userNotFound) || errors.As(err, &resourceNotFound) {
		rlog.Info(context.TODO()).Msg("User not found, returning success for security")
		return true
	}
	return false
}

func IsUserNotConfirmedError(err error) bool {
	if err == nil {
		return false
	}
	var notConfirmed *types.UserNotConfirmedException
	return errors.As(err, &notConfirmed)
}

// IsPasswordPolicyError reports the pool's password policy refusing a new password.
func IsPasswordPolicyError(err error) bool {
	var refused *types.InvalidPasswordException
	return errors.As(err, &refused)
}

// IsUserAlreadyExistsError checks if an error indicates that a user already exists
func IsUserAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	var usernameExists *types.UsernameExistsException
	var aliasExists *types.AliasExistsException
	if errors.As(err, &usernameExists) || errors.As(err, &aliasExists) {
		rlog.Info(context.TODO()).Msg("User already exists, returning success for security")
		return true
	}
	return false
}
