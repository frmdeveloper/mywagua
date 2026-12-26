package whatsmeow

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/polymorfa/libsignal-protocol-go/groups"
	groupRecord "github.com/polymorfa/libsignal-protocol-go/groups/state/record"
	"github.com/polymorfa/libsignal-protocol-go/protocol"
	"google.golang.org/protobuf/proto"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
)

const maxExclusiveParticipants = 2048

type ephemeralSenderKeyStore struct {
	lock    sync.Mutex
	records map[string]*groupRecord.SenderKey
}

func (s *ephemeralSenderKeyStore) key(senderKeyName *protocol.SenderKeyName) string {
	return senderKeyName.GroupID() + "|" + senderKeyName.Sender().String()
}

func (s *ephemeralSenderKeyStore) StoreSenderKey(ctx context.Context, senderKeyName *protocol.SenderKeyName, keyRecord *groupRecord.SenderKey) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.records == nil {
		s.records = make(map[string]*groupRecord.SenderKey)
	}
	s.records[s.key(senderKeyName)] = keyRecord
	return nil
}

func (s *ephemeralSenderKeyStore) LoadSenderKey(ctx context.Context, senderKeyName *protocol.SenderKeyName) (*groupRecord.SenderKey, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.records[s.key(senderKeyName)], nil
}

func (cli *Client) exclusiveMemberAlias(ctx context.Context, recipient types.JID) (types.JID, error) {
	switch recipient.Server {
	case types.DefaultUserServer:
		return cli.Store.LIDs.GetLIDForPN(ctx, recipient)
	case types.HiddenUserServer:
		return cli.Store.LIDs.GetPNForLID(ctx, recipient)
	default:
		return types.EmptyJID, fmt.Errorf("unsupported recipient server %s", recipient.Server)
	}
}

func (cli *Client) normalizeExclusiveParticipants(ctx context.Context, to types.JID, members, participants []types.JID) ([]types.JID, error) {
	memberSet := make(map[types.JID]bool, len(members))
	for _, member := range members {
		memberSet[member.ToNonAD()] = true
	}
	seen := make(map[types.JID]bool, len(participants))
	normalized := make([]types.JID, 0, len(participants))
	for _, participant := range participants {
		participant = participant.ToNonAD()
		if !memberSet[participant] {
			alias, err := cli.exclusiveMemberAlias(ctx, participant)
			if err != nil || !memberSet[alias] {
				return nil, fmt.Errorf("SendMessage: %s is not a member of %s", participant, to)
			}
			participant = alias
		}
		if seen[participant] {
			continue
		}
		seen[participant] = true
		normalized = append(normalized, participant)
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("SendMessage: participants option has no valid participants for %s", to)
	}
	return normalized, nil
}

func (cli *Client) relayMessage(
	ctx context.Context,
	to types.JID,
	members []types.JID,
	id types.MessageID,
	message *waE2E.Message,
	timings *MessageDebugTimings,
	extraParams nodeExtraParams,
) (string, []byte, error) {
	start := time.Now()
	plaintext, _, err := marshalMessage(to, message)
	timings.Marshal = time.Since(start)
	if err != nil {
		return "", nil, err
	}

	start = time.Now()
	keyStore := &ephemeralSenderKeyStore{}
	builder := groups.NewGroupSessionBuilder(keyStore, pbSerializer)
	senderKeyName := protocol.NewSenderKeyName(to.String(), cli.getOwnLID().SignalAddress())
	signalSKDMessage, err := builder.Create(ctx, senderKeyName)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create ephemeral sender key distribution message to send %s to %s: %w", id, to, err)
	}
	skdMessage := &waE2E.Message{
		SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{
			GroupID:                             new(to.String()),
			AxolotlSenderKeyDistributionMessage: signalSKDMessage.Serialize(),
		},
	}
	skdPlaintext, err := proto.Marshal(skdMessage)
	if err != nil {
		return "", nil, fmt.Errorf("failed to marshal sender key distribution message to send %s to %s: %w", id, to, err)
	}
	cipher := groups.NewGroupCipher(builder, senderKeyName, keyStore)
	encrypted, err := cipher.Encrypt(ctx, padMessage(plaintext))
	if err != nil {
		return "", nil, fmt.Errorf("failed to encrypt exclusive group message to send %s to %s: %w", id, to, err)
	}
	ciphertext := encrypted.SignedSerialize()
	timings.GroupEncrypt = time.Since(start)

	node, _, err := cli.prepareMessageNode(
		ctx, to, id, message, extraParams.participants, skdPlaintext, nil, timings, extraParams,
	)
	if err != nil {
		return "", nil, err
	}

	allDevices, err := cli.GetUserDevices(ctx, members)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get device list: %w", err)
	}
	allDevices = slices.DeleteFunc(allDevices, func(jid types.JID) bool {
		return jid.Server == types.HostedServer || jid.Server == types.HostedLIDServer
	})
	phash := participantListHashV2(allDevices)
	node.Attrs["phash"] = phash
	skMsg := waBinary.Node{
		Tag:     "enc",
		Content: ciphertext,
		Attrs: waBinary.Attrs{
			"v":            "2",
			"type":         "skmsg",
			"decrypt-fail": string(events.DecryptFailHide),
		},
	}
	if mediaType := getMediaTypeFromMessage(message); mediaType != "" {
		skMsg.Attrs["mediatype"] = mediaType
	}
	node.Content = append(node.GetChildren(), skMsg)

	start = time.Now()
	data, err := cli.sendNodeAndGetData(ctx, *node)
	timings.Send = time.Since(start)
	if err != nil {
		return "", nil, fmt.Errorf("failed to send message node: %w", err)
	}
	return phash, data, nil
}
