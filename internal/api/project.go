package api

import "github.com/supabase/auth/internal/models"

func userWithProjectMeta(user *models.User, projectRef string) *models.User {
	if user == nil || projectRef == "" {
		return user
	}
	out := *user
	out.AppMetaData = models.JSONMap(appMetaDataWithProject(user.AppMetaData, projectRef))
	return &out
}
