package client

import (
	"context"
	"errors"
	"fmt"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"time"
)

func (c *Client) resolveGroupSender(ctx context.Context, chat types.JID, sender string) (types.JID, error) {
	api := c.api()
	info, err := groupIdentityInfo(ctx, api, chat)
	if err != nil {
		return types.EmptyJID, err
	}
	return reactionParticipant(ctx, sender, info, api.lids())
}

func reactionParticipant(ctx context.Context, sender string, info *types.GroupInfo, lids wmstore.LIDStore) (types.JID, error) {
	phone := types.NewJID(sender, types.DefaultUserServer)
	lid := types.NewJID(sender, types.HiddenUserServer)
	member, err := uniqueParticipant(info, phone, lid)
	if err != nil {
		return types.EmptyJID, err
	}
	if member != nil {
		expectedServer := groupServer(info.AddressingMode)
		if member.JID.Server != expectedServer {
			return types.EmptyJID, errors.New("group participant has no address in the group's addressing mode")
		}
		return member.JID.ToNonAD(), nil
	}

	fromPhone, phoneErr := verifiedAlias(ctx, lids, phone)
	fromLIDPN, lidErr := verifiedAlias(ctx, lids, lid)
	if info.AddressingMode == types.AddressingModePN {
		if lidErr == nil {
			if phoneErr == nil && fromPhone != lid {
				return types.EmptyJID, errors.New("cached sender matches conflicting phone-number and LID identities")
			}
			return fromLIDPN, nil
		}
		if phoneErr == nil {
			return phone, nil
		}
		return types.EmptyJID, errors.New("no verified phone-number or LID mapping is available for the cached sender")
	}

	switch {
	case phoneErr == nil && lidErr == nil && fromPhone != lid:
		return types.EmptyJID, errors.New("cached sender matches conflicting phone-number and LID mappings")
	case phoneErr == nil:
		return fromPhone, nil
	case lidErr == nil:
		return lid, nil
	default:
		return types.EmptyJID, errors.New("no verified LID mapping is available for the cached sender")
	}
}

func groupIdentityInfo(ctx context.Context, api waBackend, chat types.JID) (*types.GroupInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := api.GetGroupInfo(ctx, chat)
	if err != nil {
		return nil, fmt.Errorf("group addressing mode is unavailable: %w", err)
	}
	if info == nil || (info.AddressingMode != types.AddressingModeLID && info.AddressingMode != types.AddressingModePN) {
		return nil, errors.New("group addressing mode is unknown")
	}
	return info, nil
}
func groupServer(mode types.AddressingMode) string {
	if mode == types.AddressingModeLID {
		return types.HiddenUserServer
	}
	return types.DefaultUserServer
}

// uniqueParticipant rejects ambiguous matches rather than picking a row based on ordering.
func uniqueParticipant(info *types.GroupInfo, ids ...types.JID) (*types.GroupParticipant, error) {
	var member *types.GroupParticipant
	for i := range info.Participants {
		p := &info.Participants[i]
		for _, id := range ids {
			if participantMatches(*p, id) {
				if member != nil {
					return nil, errors.New("cached sender matches multiple group participants")
				}
				member = p
				break
			}
		}
	}
	return member, nil
}
func alternateJID(ctx context.Context, lids wmstore.LIDStore, id types.JID) (types.JID, error) {
	if lids == nil {
		return types.EmptyJID, errors.New("LID mapping store is unavailable")
	}
	switch id.Server {
	case types.HiddenUserServer:
		return lids.GetPNForLID(ctx, id.ToNonAD())
	case types.DefaultUserServer:
		return lids.GetLIDForPN(ctx, id.ToNonAD())
	default:
		return types.EmptyJID, errors.New("not a PN or LID")
	}
}

// verifiedAlias accepts only a nonempty mapping with a matching reverse entry.
func verifiedAlias(ctx context.Context, lids wmstore.LIDStore, id types.JID) (types.JID, error) {
	alias, err := alternateJID(ctx, lids, id)
	if err != nil {
		return types.EmptyJID, err
	}
	if alias.IsEmpty() || alias.Server == id.Server {
		return types.EmptyJID, errors.New("no PN/LID mapping")
	}
	back, err := alternateJID(ctx, lids, alias)
	if err != nil {
		return types.EmptyJID, err
	}
	if back.ToNonAD() != id.ToNonAD() {
		return types.EmptyJID, errors.New("inconsistent PN/LID mapping")
	}
	return alias.ToNonAD(), nil
}
