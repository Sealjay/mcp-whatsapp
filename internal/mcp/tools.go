package mcp

import (
	"context"
	"fmt"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type toolAccess int

const (
	fullAccess toolAccess = iota + 1
	readOnlyAccess
)

type toolSpec struct {
	tool    mcp.Tool
	access  toolAccess
	policy  chatPolicy
	target  string
	handler server.ToolHandlerFunc
}

// targetArgs is embedded in the actual argument type, so checks and side
// effects see exactly the same decoded value (including duplicate keys).
type targetArgs struct {
	ChatJID         string `json:"chat_jid"`
	Recipient       string `json:"recipient"`
	TargetSenderJID string `json:"target_sender_jid"`
	SenderJID       string `json:"sender_jid"`
}

func (a targetArgs) targets() targetArgs { return a }
func scopedSpec[T interface{ targets() targetArgs }](s *Server, tool mcp.Tool, access toolAccess, target string, handler mcp.TypedToolHandlerFunc[T]) toolSpec {
	spec := toolSpec{tool: tool, access: access, policy: chatScoped, target: target}
	spec.handler = mcp.NewTypedToolHandler(func(ctx context.Context, req mcp.CallToolRequest, a T) (*mcp.CallToolResult, error) {
		if s.allow != nil {
			ids := a.targets()
			jid := ids.ChatJID
			if target == "recipient" {
				jid = ids.Recipient
			}
			if jid == "" {
				return mcp.NewToolResultError(target + ": required"), nil
			}
			for _, id := range []string{jid, ids.SenderJID, ids.TargetSenderJID} {
				if id != "" && !s.allow.Allows(ctx, id) {
					return mcp.NewToolResultError(errChatNotAllowed.Error()), nil
				}
			}
		}
		if s.sendGuarded(tool.Name, access) {
			ids := a.targets()
			jid := ids.ChatJID
			if target == "recipient" {
				jid = ids.Recipient
			}
			if jid == "" || !s.sendAllow.Allows(ctx, jid) {
				return mcp.NewToolResultError(errSendNotAllowed.Error()), nil
			}
		}
		return handler(ctx, req, a)
	})
	return spec
}
func (s *Server) toolSpecs() []toolSpec {
	specs := []toolSpec{
		s.blockContactTool(),
		s.createEventTool(),
		s.createGroupTool(),
		s.deleteMessageTool(),
		s.downloadMediaTool(),
		s.editMessageTool(),
		s.getBlocklistTool(),
		s.getChatTool(),
		s.getGroupInfoTool(),
		s.getGroupInviteLinkTool(),
		s.getMessageContextTool(),
		s.getPollResultsTool(),
		s.getPrivacySettingsTool(),
		s.getStatusTool(),
		s.isOnWhatsAppTool(),
		s.joinGroupWithLinkTool(),
		s.leaveGroupTool(),
		s.listChatsTool(),
		s.listEventsTool(),
		s.listGroupsTool(s.client.ListJoinedGroups),
		s.listMessagesTool(),
		s.markChatReadTool(),
		s.markReadTool(),
		s.pairingStatusTool(),
		s.pollMessagesTool(),
		s.requestSyncTool(),
		s.searchContactsTool(),
		s.sendAudioMessageTool(),
		s.sendContactCardTool(),
		s.sendFileTool(),
		s.sendMessageTool(),
		s.sendPollTool(),
		s.sendPollVoteTool(),
		s.sendPresenceTool(),
		s.sendReactionTool(),
		s.sendReplyTool(),
		s.sendTypingTool(),
		s.setGroupAnnounceTool(),
		s.setGroupLockedTool(),
		s.setGroupNameTool(),
		s.setGroupTopicTool(),
		s.setPrivacySettingTool(),
		s.setStatusMessageTool(),
		s.transcribeAudioTool(),
		s.unblockContactTool(),
		s.updateGroupParticipantsTool(),
	}
	if s.labelsEnabled {
		specs = append(specs,
			s.getChatLabelsTool(),
			s.listChatsByLabelTool(),
			s.listLabelsTool(),
			s.resyncLabelsTool(),
		)
	}
	return specs
}
func (s *Server) registerTools() {
	for _, spec := range s.toolSpecs() {
		s.register(spec)
	}
}
func (s *Server) register(spec toolSpec) {
	if spec.access != fullAccess && spec.access != readOnlyAccess || spec.policy < chatDenied || spec.policy > chatFiltered || (spec.policy == chatScoped && spec.target != "chat_jid" && spec.target != "recipient") {
		panic(fmt.Sprintf("unclassified tool: %s", spec.tool.Name))
	}
	if s.readOnly && spec.access != readOnlyAccess || s.allow != nil && spec.policy == chatDenied {
		return
	}
	if s.sendGuarded(spec.tool.Name, spec.access) && spec.policy != chatScoped {
		return
	}
	s.mcp.AddTool(spec.tool, spec.handler)
}
