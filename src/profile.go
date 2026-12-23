package src

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/utils/httputil"
)

var profileTool = object{
	"name":        "set_profile",
	"description": "Change your Discord bot's global name, avatar, or both. Omit anything you want to keep. Use either avatar or avatar_url for a PNG, JPEG or GIF up to 8 MiB.",
	"inputSchema": object{
		"type": "object",
		"properties": object{
			"display_name": object{
				"type":        "string",
				"description": "The bot's global Discord username. Server nicknames stay unchanged.",
				"minLength":   2,
				"maxLength":   32,
			},
			"avatar": object{
				"type":        "object",
				"description": "An image file from ChatGPT.",
				"properties": object{
					"download_url": object{"type": "string"},
					"file_id":      object{"type": "string"},
					"file_name":    object{"type": "string"},
					"mime_type":    object{"type": "string"},
				},
				"required":             []string{"download_url", "file_id"},
				"additionalProperties": false,
			},
			"avatar_url": object{
				"type":        "string",
				"description": "A direct public HTTPS link to the image.",
				"format":      "uri",
			},
		},
		"minProperties":        1,
		"additionalProperties": false,
	},
	"_meta": object{"openai/fileParams": []string{"avatar"}},
	"annotations": object{
		"readOnlyHint":    false,
		"destructiveHint": true,
		"openWorldHint":   true,
		"idempotentHint":  false,
	},
	"securitySchemes": []object{{"type": "oauth2", "scopes": []string{scope}}},
}

type profileUpdate struct {
	DisplayName *string `json:"display_name"`
	AvatarURL   *string `json:"avatar_url"`
	Avatar      *struct {
		DownloadURL string `json:"download_url"`
		FileID      string `json:"file_id"`
		FileName    string `json:"file_name"`
		MimeType    string `json:"mime_type"`
	} `json:"avatar"`
}

func downloadAvatar(ctx context.Context, raw string) (*api.Image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil || !validHTTPS(raw, req.URL) {
		return nil, invalidParams
	}
	resp, err := publicHTTP.Do(req)
	if err != nil {
		return nil, errors.New("Couldn't download the avatar. Use a direct public HTTPS link.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Couldn't download the avatar (HTTP %d). Use a direct link.", resp.StatusCode)
	}

	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errors.New("Couldn't read the avatar.")
	}
	image := &api.Image{Content: data, ContentType: http.DetectContentType(data)}
	if image.Validate(limit) != nil {
		return nil, errors.New("Use a PNG, JPEG or GIF up to 8 MiB.")
	}
	return image, nil
}

func profileError(err error) string {
	var failure *httputil.HTTPError
	if !errors.As(err, &failure) {
		log.Printf("set_profile PATCH /users/@me failed: %v", err)
		return "Couldn't confirm the profile update with Discord."
	}

	log.Printf("set_profile PATCH /users/@me HTTP %d body=%.4096q", failure.Status, failure.Body)
	if failure.Status == http.StatusTooManyRequests {
		return "Discord is rate limiting profile changes. Try again later."
	}

	var fields map[string]struct {
		Errors []struct{ Code, Message string } `json:"_errors"`
	}
	outcome := fmt.Sprintf("Discord rejected the profile update (HTTP %d).", failure.Status)
	if err := failure.Errors.UnmarshalTo(&fields); err != nil || len(fields) == 0 {
		return strings.TrimSpace(outcome + " " + failure.Message)
	}
	for field, validation := range fields {
		for _, problem := range validation.Errors {
			if problem.Code == "USERNAME_RATE_LIMIT" {
				return "Discord is rate limiting username changes (USERNAME_RATE_LIMIT). Try again later. You can still update the avatar separately."
			}
			outcome += fmt.Sprintf(" %s (%s): %s", field, problem.Code, problem.Message)
		}
	}
	return outcome
}

func (b *discordBot) setProfile(ctx context.Context, token string, p profileUpdate) (any, error) {
	if p.Avatar != nil {
		if p.AvatarURL != nil || p.Avatar.FileID == "" {
			return nil, invalidParams
		}
		p.AvatarURL = &p.Avatar.DownloadURL
	}
	if p.DisplayName == nil && p.AvatarURL == nil {
		return nil, invalidParams
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var name string
	// Arikawa's ModifyCurrentUser sends the avatar as "image".
	payload := object{}
	if p.DisplayName != nil {
		name = strings.TrimSpace(*p.DisplayName)
		if n := utf8.RuneCountInString(name); n < 2 || n > 32 {
			return nil, invalidParams
		}
		payload["username"] = name
	}
	if p.AvatarURL != nil {
		avatar, err := downloadAvatar(ctx, *p.AvatarURL)
		if err == invalidParams {
			return nil, err
		}
		if err != nil {
			return toolResult("set_profile", err.Error(), true), nil
		}
		payload["avatar"] = avatar
	}
	if err := authenticated(token, func(*state) error { return nil }); err != nil {
		return nil, err
	}
	var user discord.User
	err := b.client.WithContext(ctx).RequestJSON(
		&user, http.MethodPatch, api.EndpointMe, httputil.WithJSONBody(payload),
	)
	if err != nil {
		return toolResult("set_profile", profileError(err), true), nil
	}
	if name != "" && user.DisplayOrUsername() != name {
		outcome := fmt.Sprintf("Discord returned the name %q instead of %q.", user.DisplayOrUsername(), name)
		log.Printf("set_profile %s", outcome)
		return toolResult("set_profile", outcome, true), nil
	}
	outcome := fmt.Sprintf("Updated your Discord profile. Your global name is %q.", user.DisplayOrUsername())
	return toolResult("set_profile", outcome, false), nil
}
