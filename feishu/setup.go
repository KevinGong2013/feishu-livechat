package feishu

import (
	"context"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Chat is a group the bot belongs to.
type Chat struct {
	ChatID string `json:"chat_id"`
	Name   string `json:"name"`
}

// CreateTopicGroup creates a private group in 话题 mode with the bot as its
// owner — which is what lets the bot @所有人 on every root card — adds the
// given members (open_ids) and returns its chat id. Other agents join
// through ShareLink.
func (c *Client) CreateTopicGroup(ctx context.Context, name, description string, memberOpenIDs ...string) (string, error) {
	body := larkim.NewCreateChatReqBodyBuilder().
		Name(name).
		Description(description).
		ChatMode("group").
		ChatType("private").
		GroupMessageType(larkim.CreateChatGroupMessageTypeThread)
	if len(memberOpenIDs) > 0 {
		body.UserIdList(memberOpenIDs)
	}
	resp, err := c.api.Im.Chat.Create(ctx, larkim.NewCreateChatReqBuilder().
		UserIdType("open_id").
		Body(body.Build()).
		Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", apiErr("create group", resp.CodeError)
	}
	return deref(resp.Data.ChatId), nil
}

// ListChats returns the groups the bot is in, for picking an existing
// 话题群 during setup.
func (c *Client) ListChats(ctx context.Context) ([]Chat, error) {
	var out []Chat
	pageToken := ""
	for {
		b := larkim.NewListChatReqBuilder().PageSize(100)
		if pageToken != "" {
			b.PageToken(pageToken)
		}
		resp, err := c.api.Im.Chat.List(ctx, b.Build())
		if err != nil {
			return nil, err
		}
		if !resp.Success() {
			return nil, apiErr("list groups", resp.CodeError)
		}
		if resp.Data != nil {
			for _, item := range resp.Data.Items {
				if item == nil {
					continue
				}
				out = append(out, Chat{ChatID: deref(item.ChatId), Name: deref(item.Name)})
			}
			if resp.Data.HasMore != nil && *resp.Data.HasMore && resp.Data.PageToken != nil {
				pageToken = *resp.Data.PageToken
				continue
			}
		}
		return out, nil
	}
}

// ShareLink returns a link agents open to join the group. validity is
// "week", "year" or "permanently".
func (c *Client) ShareLink(ctx context.Context, chatID, validity string) (string, error) {
	resp, err := c.api.Im.Chat.Link(ctx, larkim.NewLinkChatReqBuilder().
		ChatId(chatID).
		Body(larkim.NewLinkChatReqBodyBuilder().ValidityPeriod(validity).Build()).
		Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", apiErr("share link", resp.CodeError)
	}
	return deref(resp.Data.ShareLink), nil
}
