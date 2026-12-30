package mcpserver

import (
	"context"
	"fmt"
	"slices"

	"github.com/krau/btts/database"
	"github.com/krau/btts/service/agent"
)

type principalContextKey struct{}

// Principal represents an authenticated MCP caller and its immutable chat scope.
// It reuses service/agent.Scope as the hard chat boundary.
type Principal struct {
	ClientID string
	AuthType string
	Master   bool
	APIKeyID uint
	Scope    agent.Scope
}

// WithPrincipal attaches an authenticated Principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext extracts the authenticated Principal from ctx, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	return p, ok
}

// AllowsChat reports whether the principal is allowed to access chatID.
// Unauthenticated or empty-scope non-master principals are always denied (fail-closed).
func (p Principal) AllowsChat(chatID int64) bool {
	if chatID == 0 {
		return false
	}
	if p.Master {
		return true
	}
	if len(p.Scope.AllowedChatIDs) == 0 {
		return false
	}
	return slices.Contains(p.Scope.AllowedChatIDs, chatID)
}

// FilterIndexChats returns the subset of indexed chats visible to the principal.
func (p Principal) FilterIndexChats(chats []*database.IndexChat) []*database.IndexChat {
	if p.Master {
		out := make([]*database.IndexChat, 0, len(chats))
		for _, ch := range chats {
			if ch != nil {
				out = append(out, ch)
			}
		}
		return out
	}
	if len(p.Scope.AllowedChatIDs) == 0 {
		return nil
	}
	allowedSet := make(map[int64]struct{}, len(p.Scope.AllowedChatIDs))
	for _, id := range p.Scope.AllowedChatIDs {
		allowedSet[id] = struct{}{}
	}
	out := make([]*database.IndexChat, 0, len(chats))
	for _, ch := range chats {
		if ch == nil {
			continue
		}
		if _, ok := allowedSet[ch.ChatID]; ok {
			out = append(out, ch)
		}
	}
	return out
}

// ResolveSearchChats resolves requested chat IDs against the principal's scope.
// Non-master principals can never widen their scope or search AllChats.
func (p Principal) ResolveSearchChats(requested []int64) (chatID int64, chatIDs []int64, allChats bool, err error) {
	cleaned := dedupeNonZeroInt64(requested)
	if p.Master {
		switch len(cleaned) {
		case 0:
			return 0, nil, true, nil
		case 1:
			return cleaned[0], nil, false, nil
		default:
			return 0, cleaned, false, nil
		}
	}

	allowed := dedupeNonZeroInt64(p.Scope.AllowedChatIDs)
	if len(allowed) == 0 {
		return 0, nil, false, fmt.Errorf("no chats allowed for this credential")
	}
	if len(cleaned) == 0 {
		if len(allowed) == 1 {
			return allowed[0], nil, false, nil
		}
		return 0, allowed, false, nil
	}

	allowedSet := make(map[int64]struct{}, len(allowed))
	for _, id := range allowed {
		allowedSet[id] = struct{}{}
	}
	for _, id := range cleaned {
		if _, ok := allowedSet[id]; !ok {
			return 0, nil, false, fmt.Errorf("chat_id %d is outside the allowed scope", id)
		}
	}
	if len(cleaned) == 1 {
		return cleaned[0], nil, false, nil
	}
	return 0, cleaned, false, nil
}

func dedupeNonZeroInt64(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// Store abstracts read-only database lookups used by MCP auth and tools.
type Store interface {
	GetAllIndexChats(ctx context.Context) ([]*database.IndexChat, error)
	GetIndexChat(ctx context.Context, chatID int64) (*database.IndexChat, error)
	GetUserInfo(ctx context.Context, userID int64) (*database.UserInfo, error)
	GetApiKeyByHash(ctx context.Context, hash string) (*database.ApiKey, error)
	GetApiKeyByID(ctx context.Context, id uint) (*database.ApiKey, error)
}

// DatabaseStore delegates Store operations to the global BTTS database package.
type DatabaseStore struct{}

func (DatabaseStore) GetAllIndexChats(ctx context.Context) ([]*database.IndexChat, error) {
	return database.GetAllIndexChats(ctx)
}

func (DatabaseStore) GetIndexChat(ctx context.Context, chatID int64) (*database.IndexChat, error) {
	return database.GetIndexChat(ctx, chatID)
}

func (DatabaseStore) GetUserInfo(ctx context.Context, userID int64) (*database.UserInfo, error) {
	return database.GetUserInfo(ctx, userID)
}

func (DatabaseStore) GetApiKeyByHash(ctx context.Context, hash string) (*database.ApiKey, error) {
	return database.GetApiKeyByHash(ctx, hash)
}

func (DatabaseStore) GetApiKeyByID(ctx context.Context, id uint) (*database.ApiKey, error) {
	return database.GetApiKeyByID(ctx, id)
}
