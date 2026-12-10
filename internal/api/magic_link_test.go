package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supabase/auth/internal/models"
)

func TestUserWithMagicLinkData(t *testing.T) {
	user := &models.User{
		UserMetaData: models.JSONMap{
			"app_title": "Stored title",
			"app_url":   "https://stored.example.com",
			"stored":    "preserved",
			"removed":   "old value",
		},
	}

	mailUser := userWithMagicLinkData(user, map[string]interface{}{
		"app_title": "A Perfect 10",
		"app_url":   "https://preview.verdent.ai",
		"request":   "added",
		"removed":   nil,
	})

	require.NotSame(t, user, mailUser)
	require.Equal(t, models.JSONMap{
		"app_title": "A Perfect 10",
		"app_url":   "https://preview.verdent.ai",
		"stored":    "preserved",
		"request":   "added",
	}, mailUser.UserMetaData)
	require.Equal(t, models.JSONMap{
		"app_title": "Stored title",
		"app_url":   "https://stored.example.com",
		"stored":    "preserved",
		"removed":   "old value",
	}, user.UserMetaData)
}

func TestUserWithMagicLinkDataPreservesUserForEmptyData(t *testing.T) {
	user := &models.User{
		UserMetaData: models.JSONMap{"app_title": "Stored title"},
	}

	require.Same(t, user, userWithMagicLinkData(user, nil))
	require.Same(t, user, userWithMagicLinkData(user, map[string]interface{}{}))
}

func TestMagicLinkDataDoesNotPersistForExistingUser(t *testing.T) {
	api, config, err := setupAPIForTest()
	require.NoError(t, err)
	defer api.db.Close()
	models.TruncateAll(api.db)

	user, err := models.NewUser("", "existing@example.com", "password", config.JWT.Aud, map[string]interface{}{
		"app_title": "Stored title",
		"stored":    "preserved",
	})
	require.NoError(t, err)
	confirmedAt := time.Now()
	user.EmailConfirmedAt = &confirmedAt
	require.NoError(t, api.db.Create(user))

	var body bytes.Buffer
	require.NoError(t, json.NewEncoder(&body).Encode(OtpParams{
		Email:      user.GetEmail(),
		CreateUser: true,
		Data: map[string]interface{}{
			"app_title": "A Perfect 10",
			"app_url":   "https://preview.verdent.ai",
		},
	}))
	req := httptest.NewRequest(http.MethodPost, "/otp", &body)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	api.handler.ServeHTTP(response, req)

	require.Equal(t, http.StatusOK, response.Code)
	storedUser, err := models.FindUserByEmailAndAudience(api.db, user.GetEmail(), config.JWT.Aud)
	require.NoError(t, err)
	require.NotEmpty(t, storedUser.RecoveryToken)
	require.NotNil(t, storedUser.RecoverySentAt)
	require.Equal(t, models.JSONMap{
		"app_title": "Stored title",
		"stored":    "preserved",
	}, storedUser.UserMetaData)
}
