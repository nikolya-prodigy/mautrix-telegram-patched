// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package connector

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/connector/store"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func TestZeroMemberSyncDoesNotFetchAdmins(t *testing.T) {
	tc := &TelegramClient{main: &TelegramConnector{}}
	members := &bridgev2.ChatMemberList{}
	for _, hidden := range []bool{false, true} {
		mfm := &memberFetchMeta{Input: &tg.InputChannel{ChannelID: 123}, ParticipantsHidden: hidden}
		require.NoError(t, tc.fillChannelMembers(context.Background(), mfm, members))
		require.NoError(t, tc.fillTopicMembers(context.Background(), 123, mfm, members))
	}
	require.Empty(t, members.MemberMap)
}

func newPolicyTestDatabase(t *testing.T) *database.Database {
	t.Helper()
	db, err := dbutil.NewWithDialect(":memory:?_foreign_keys=on", "sqlite3")
	require.NoError(t, err)
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	bridgeDB := database.New("", database.MetaTypes{}, db)
	require.NoError(t, bridgeDB.Upgrade(context.Background()))
	return bridgeDB
}

func TestPollCapabilitiesDoNotCreateGhosts(t *testing.T) {
	bridgeDB := newPolicyTestDatabase(t)
	tc := &TelegramClient{main: &TelegramConnector{Bridge: &bridgev2.Bridge{DB: bridgeDB}}}
	isBot, threaded := tc.isBotUser(context.Background(), 123)
	require.False(t, isBot)
	require.False(t, threaded)
	var count int
	require.NoError(t, bridgeDB.QueryRow(context.Background(), "SELECT COUNT(*) FROM ghost").Scan(&count))
	require.Zero(t, count)
}

type policyMatrix struct{ bridgev2.MatrixConnector }

func (policyMatrix) Init(*bridgev2.Bridge)                           {}
func (policyMatrix) BotIntent() bridgev2.MatrixAPI                   { return nil }
func (policyMatrix) GhostIntent(networkid.UserID) bridgev2.MatrixAPI { return nil }

func TestReactionSyncOnlyIncludesKnownSenders(t *testing.T) {
	ctx := context.Background()
	tc := &TelegramClient{
		telegramUserID: 1, main: &TelegramConnector{},
		metadata: &UserLoginMetadata{IsBot: true},
	}
	br := bridgev2.NewBridge("", newPolicyTestDatabase(t).Database, zerolog.Nop(), nil, policyMatrix{}, tc.main, commands.NewProcessor)
	tc.main.Config.PortalApproval.Enabled = true
	for _, id := range []int64{2, 3} {
		require.NoError(t, br.DB.Ghost.Insert(ctx, &database.Ghost{
			ID: ids.MakeUserID(id), NameSet: id == 2, Metadata: &GhostMetadata{},
		}))
	}
	peer := &tg.PeerChannel{ChannelID: 42}
	input := tg.MessageReactions{Results: []tg.ReactionCount{{Count: 4}}}
	for _, id := range []int64{1, 2, 3, 4} {
		input.RecentReactions = append(input.RecentReactions, tg.MessagePeerReaction{
			PeerID: &tg.PeerUser{UserID: id}, Reaction: &tg.ReactionEmoji{Emoticon: "x"},
		})
	}
	data, err := tc.prepareReactionSync(ctx, peer, 42, input)
	require.NoError(t, err)
	require.True(t, data.HasAllUsers)
	require.Len(t, data.Users, 2)
	require.Contains(t, data.Users, ids.MakeUserID(1))
	require.Contains(t, data.Users, ids.MakeUserID(2))
	ghost, err := br.DB.Ghost.GetByID(ctx, ids.MakeUserID(4))
	require.NoError(t, err)
	require.Nil(t, ghost)

	tc.main.Config.PortalApproval.Enabled = false
	data, err = tc.prepareReactionSync(ctx, peer, 42, input)
	require.NoError(t, err)
	require.Len(t, data.Users, 4)
}

func TestDialogMigrationSkipsUnbridgedChats(t *testing.T) {
	ctx := context.Background()
	bridgeDB := newPolicyTestDatabase(t)
	tc := &TelegramClient{main: &TelegramConnector{
		Bridge: &bridgev2.Bridge{Config: &bridgeconfig.BridgeConfig{}, DB: bridgeDB},
		Config: TelegramConfig{AlwaysTombstoneOnSupergroupMigration: true},
	}}
	migrated, err := tc.checkDialogMigrated(ctx, &tg.Dialog{Peer: &tg.PeerChat{ChatID: 42}}, map[int64]tg.ChatClass{
		42: &tg.Chat{ID: 42, MigratedTo: &tg.InputChannel{ChannelID: 123}},
	})
	require.NoError(t, err)
	require.True(t, migrated)
	var count int
	require.NoError(t, bridgeDB.QueryRow(ctx, "SELECT COUNT(*) FROM portal").Scan(&count))
	require.Zero(t, count)
}

func TestGapRecoverySkipsDialogFetchWhenDisabled(t *testing.T) {
	tc := &TelegramClient{main: &TelegramConnector{}}
	require.NoError(t, tc.onDifferenceTooLong(context.Background(), 1))
}

func TestUnsupportedServiceMessageIsNotQueued(t *testing.T) {
	tc := &TelegramClient{}
	msg := &tg.MessageService{Action: &tg.MessageActionChatEditTitle{}}
	require.False(t, isBridgeableServiceMessage(msg))
	require.NoError(t, tc.handleServiceMessageWithConverter(simplevent.EventMeta{}, msg))
}

func TestForumTopicSyncHonorsCreationLimitAndParentApproval(t *testing.T) {
	ctx := context.Background()
	bridgeDB := newPolicyTestDatabase(t)
	telegramStore := store.NewStore(bridgeDB.Database, nil)
	require.NoError(t, telegramStore.Upgrade(ctx))
	tc := &TelegramClient{telegramUserID: 1, main: &TelegramConnector{
		Bridge: &bridgev2.Bridge{Config: &bridgeconfig.BridgeConfig{}, DB: bridgeDB},
		Store:  telegramStore,
	}}
	tc.main.Config.PortalApproval.Enabled = true
	tc.main.Config.PortalApproval.Pending.Enabled = true
	channel := &tg.Channel{ID: 42, Megagroup: true, Forum: true, Title: "Test forum"}
	parentKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ID, 0)
	topicKey := tc.makePortalKeyFromID(ids.PeerTypeChannel, channel.ID, 2)

	allowed, err := tc.forumTopicSyncAllowed(ctx, topicKey, channel, false)
	require.NoError(t, err)
	require.False(t, allowed)
	approval, err := telegramStore.Approval.GetByPortal(ctx, tc.telegramUserID, parentKey.ID, parentKey.Receiver)
	require.NoError(t, err)
	require.Nil(t, approval)

	allowed, err = tc.forumTopicSyncAllowed(ctx, topicKey, channel, true)
	require.NoError(t, err)
	require.False(t, allowed)
	approval, err = telegramStore.Approval.GetByPortal(ctx, tc.telegramUserID, parentKey.ID, parentKey.Receiver)
	require.NoError(t, err)
	require.NotNil(t, approval)
	require.Equal(t, store.PortalApprovalPending, approval.Status)

	approval.Status = store.PortalApprovalAllowed
	_, err = telegramStore.Approval.Upsert(ctx, *approval, true)
	require.NoError(t, err)
	allowed, err = tc.forumTopicSyncAllowed(ctx, topicKey, channel, true)
	require.NoError(t, err)
	require.True(t, allowed)
	allowed, err = tc.forumTopicSyncAllowed(ctx, topicKey, channel, false)
	require.NoError(t, err)
	require.False(t, allowed)
}

func TestMatrixCreationCallsGoThroughPolicy(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to locate test file")
	}
	connectorDir := filepath.Dir(filename)
	directCreateCall := regexp.MustCompile(`\.Get(?:GhostByID|PortalByKey)\s*\(`)

	var offenders []string
	err := filepath.WalkDir(connectorDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		} else if d.IsDir() {
			if d.Name() == "store" {
				return filepath.SkipDir
			}
			return nil
		}
		base := filepath.Base(path)
		if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") || base == "creation_policy.go" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for lineNo, line := range strings.Split(string(data), "\n") {
			if directCreateCall.MatchString(line) {
				rel, _ := filepath.Rel(connectorDir, path)
				offenders = append(offenders, rel+":"+strconv.Itoa(lineNo+1)+": "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("direct Matrix ghost/portal creation calls must use creation_policy.go:\n%s", strings.Join(offenders, "\n"))
	}
}

func TestPortalApprovalAutoCreateMatrix(t *testing.T) {
	botsAllowed := true
	botsDenied := false
	tests := []struct {
		name string
		cfg  func(*TelegramConfig)
		info portalApprovalInfo
		want bool
	}{
		{
			name: "private chats can be auto-created",
			cfg: func(cfg *TelegramConfig) {
				cfg.PortalApproval.AutoCreate.PrivateChats = true
			},
			info: portalApprovalInfo{PeerType: string(ids.PeerTypeUser)},
			want: true,
		},
		{
			name: "bots can be denied separately from private chats",
			cfg: func(cfg *TelegramConfig) {
				cfg.PortalApproval.AutoCreate.PrivateChats = true
				cfg.PortalApproval.AutoCreate.Bots = &botsDenied
			},
			info: portalApprovalInfo{PeerType: string(ids.PeerTypeUser), IsBot: true},
			want: false,
		},
		{
			name: "bots can be allowed separately from private chats",
			cfg: func(cfg *TelegramConfig) {
				cfg.PortalApproval.AutoCreate.PrivateChats = false
				cfg.PortalApproval.AutoCreate.Bots = &botsAllowed
			},
			info: portalApprovalInfo{PeerType: string(ids.PeerTypeUser), IsBot: true},
			want: true,
		},
		{
			name: "groups are denied by default",
			cfg:  func(cfg *TelegramConfig) {},
			info: portalApprovalInfo{PeerType: string(ids.PeerTypeChat)},
			want: false,
		},
		{
			name: "supergroups use their own setting",
			cfg: func(cfg *TelegramConfig) {
				cfg.PortalApproval.AutoCreate.Supergroups = true
			},
			info: portalApprovalInfo{PeerType: "supergroup"},
			want: true,
		},
		{
			name: "channels are denied by default",
			cfg:  func(cfg *TelegramConfig) {},
			info: portalApprovalInfo{PeerType: string(ids.PeerTypeChannel)},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := TelegramConfig{}
			tt.cfg(&cfg)
			client := &TelegramClient{main: &TelegramConnector{Config: cfg}}
			if got := client.portalApprovalAutoAllowed(tt.info); got != tt.want {
				t.Fatalf("portalApprovalAutoAllowed() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPortalApprovalInfoFromCommunity(t *testing.T) {
	client := &TelegramClient{}
	portalKey := networkid.PortalKey{ID: ids.MakePortalID(ids.PeerTypeChannel, 42)}
	info := client.portalApprovalInfoFromObject(portalKey, &tg.Community{ID: 42, Title: "Test community"})

	if info.PeerType != string(ids.PeerTypeChannel) {
		t.Fatalf("community peer type = %q, want %q", info.PeerType, ids.PeerTypeChannel)
	} else if info.EntityID != 42 {
		t.Fatalf("community entity ID = %d, want 42", info.EntityID)
	} else if info.Title != "Test community" {
		t.Fatalf("community title = %q, want %q", info.Title, "Test community")
	}
}
