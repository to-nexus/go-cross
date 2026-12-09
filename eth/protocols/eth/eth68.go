// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/tracker"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

// ##CROSS: legacy sync
// This file keeps the eth/68 protocol, which upstream dropped in v1.17.1. Cross nodes only speak eth/68:
// the status carries the total difficulty, blocks are propagated with NewBlock/NewBlockHashes, and
// receipts use the eth/68 network encoding.

// ETH68 is the eth protocol version used by Cross nodes.
const ETH68 = 68

var errDecode = errors.New("invalid message")

// This is just a sanity limit for the size of a single receipt.
const maxReceiptSize = 16 * 1024 * 1024

// This is the maximum number of block hash announcements in a NewBlockHashes
// message. Honest peers announce freshly mined blocks one (rarely a handful)
// at a time, so this is only there to cap the amount of work a malicious peer
// can trigger downstream (e.g. per-hash lookups) with a single message.
const maxNewBlockHashes = 1024

// eth68 is the message handler table of eth/68.
var eth68 = map[uint64]msgHandler{
	NewBlockHashesMsg:             handleNewBlockhashes,
	NewBlockMsg:                   handleNewBlock,
	TransactionsMsg:               handleTransactions,
	NewPooledTransactionHashesMsg: handleNewPooledTransactionHashes,
	GetBlockHeadersMsg:            handleGetBlockHeaders,
	BlockHeadersMsg:               handleBlockHeaders,
	GetBlockBodiesMsg:             handleGetBlockBodies,
	BlockBodiesMsg:                handleBlockBodies,
	GetReceiptsMsg:                handleGetReceipts68,
	ReceiptsMsg:                   handleReceipts68,
	GetPooledTransactionsMsg:      handleGetPooledTransactions,
	PooledTransactionsMsg:         handlePooledTransactions,
}

// StatusPacket68 is the network packet for the status message of eth/68.
type StatusPacket68 struct {
	ProtocolVersion uint32
	NetworkID       uint64
	TD              *big.Int
	Head            common.Hash
	Genesis         common.Hash
	ForkID          forkid.ID
}

// NewBlockHashesPacket is the network packet for the block announcements.
type NewBlockHashesPacket []struct {
	Hash   common.Hash // Hash of one particular block being announced
	Number uint64      // Number of one particular block being announced
}

// Unpack retrieves the block hashes and numbers from the announcement packet
// and returns them in a split flat format that's more consistent with the
// internal data structures.
func (p *NewBlockHashesPacket) Unpack() ([]common.Hash, []uint64) {
	var (
		hashes  = make([]common.Hash, len(*p))
		numbers = make([]uint64, len(*p))
	)
	for i, body := range *p {
		hashes[i], numbers[i] = body.Hash, body.Number
	}
	return hashes, numbers
}

// NewBlockPacket is the network packet for the block propagation message.
type NewBlockPacket struct {
	Block    *types.Block
	TD       *big.Int
	Sidecars types.BlobSidecars `rlp:"optional"` // ##CROSS: blob sidecars
}

// sanityCheck verifies that the values are reasonable, as a DoS protection
func (request *NewBlockPacket) sanityCheck() error {
	if err := request.Block.SanityCheck(); err != nil {
		return err
	}
	//TD at mainnet block #7753254 is 76 bits. If it becomes 100 million times
	// larger, it will still fit within 100 bits
	if tdlen := request.TD.BitLen(); tdlen > 100 {
		return fmt.Errorf("too large block TD: bitlen %d", tdlen)
	}
	// ##CROSS: blob sidecars
	if len(request.Sidecars) > 0 {
		for _, sidecar := range request.Sidecars {
			if err := sidecar.SanityCheck(request.Block.Number(), request.Block.Hash()); err != nil {
				return err
			}
		}
	}
	// ##
	return nil
}

// ##CROSS: blob sidecars
// blockBodyWithSidecars is the block body served to Cross peers, which carries the blob sidecars.
// It keeps the eager field types of v1.4.x, so the encoding stays the same.
type blockBodyWithSidecars struct {
	Transactions []*types.Transaction
	Uncles       []*types.Header
	Withdrawals  []*types.Withdrawal `rlp:"optional"`
	Sidecars     types.BlobSidecars  `rlp:"optional"`
}

// ##

// Unpack decodes the bodies into the flat format used by the legacy downloader and the block fetcher.
// A missing optional field stays nil, a present one is a non-nil slice, as with the eager decoding of v1.4.x.
func (p *BlockBodiesResponse) Unpack() ([][]*types.Transaction, [][]*types.Header, [][]*types.Withdrawal, []types.BlobSidecars, error) {
	var (
		txset         = make([][]*types.Transaction, len(*p))
		uncleset      = make([][]*types.Header, len(*p))
		withdrawalset = make([][]*types.Withdrawal, len(*p))
		sidecarset    = make([]types.BlobSidecars, len(*p))
		err           error
	)
	for i := range *p {
		body := &(*p)[i]
		if txset[i], err = body.Transactions.Items(); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("body %d: invalid transactions: %w", i, err)
		}
		if uncleset[i], err = body.Uncles.Items(); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("body %d: invalid uncles: %w", i, err)
		}
		if body.Withdrawals != nil {
			if withdrawalset[i], err = body.Withdrawals.Items(); err != nil {
				return nil, nil, nil, nil, fmt.Errorf("body %d: invalid withdrawals: %w", i, err)
			}
			if withdrawalset[i] == nil {
				withdrawalset[i] = []*types.Withdrawal{}
			}
		}
		if body.Sidecars != nil {
			sidecars, err := body.Sidecars.Items()
			if err != nil {
				return nil, nil, nil, nil, fmt.Errorf("body %d: invalid sidecars: %w", i, err)
			}
			if sidecars == nil {
				sidecars = types.BlobSidecars{}
			}
			sidecarset[i] = sidecars
		}
	}
	return txset, uncleset, withdrawalset, sidecarset, nil
}

// ReceiptsPacket68 is the network packet for block receipts distribution with
// request ID wrapping, in the eth/68 encoding.
type ReceiptsPacket68 struct {
	RequestId uint64
	List      []*ReceiptList68
}

// ReceiptsRLPPacket68 is the encoded eth/68 receipts response with request ID wrapping.
type ReceiptsRLPPacket68 struct {
	RequestId           uint64
	ReceiptsRLPResponse []rlp.RawValue
}

func (*StatusPacket68) Name() string { return "Status" }
func (*StatusPacket68) Kind() byte   { return StatusMsg }

func (*NewBlockHashesPacket) Name() string { return "NewBlockHashes" }
func (*NewBlockHashesPacket) Kind() byte   { return NewBlockHashesMsg }

func (*NewBlockPacket) Name() string { return "NewBlock" }
func (*NewBlockPacket) Kind() byte   { return NewBlockMsg }

// handshake68 executes the eth/68 handshake, exchanging the total difficulty.
func (p *Peer) handshake68(networkID uint64, chain forkid.Blockchain) error {
	var (
		genesis    = chain.Genesis()
		latest     = chain.CurrentHeader()
		forkID     = forkid.NewID(chain.Config(), genesis, latest.Number.Uint64(), latest.Time)
		forkFilter = forkid.NewFilter(chain)
		td         = chain.GetTd(latest.Hash(), latest.Number.Uint64())
	)
	errc := make(chan error, 2)
	go func() {
		pkt := &StatusPacket68{
			ProtocolVersion: uint32(p.version),
			NetworkID:       networkID,
			TD:              td,
			Head:            latest.Hash(),
			Genesis:         genesis.Hash(),
			ForkID:          forkID,
		}
		errc <- p2p.Send(p.rw, StatusMsg, pkt)
	}()
	var status StatusPacket68 // safe to read after two values have been received from errc
	go func() {
		errc <- p.readStatus68(networkID, &status, genesis.Hash(), forkFilter)
	}()
	if err := waitForHandshake(errc, p); err != nil {
		return err
	}
	p.td, p.head = status.TD, status.Head

	// TD at mainnet block #7753254 is 76 bits. If it becomes 100 million times
	// larger, it will still fit within 100 bits
	if tdlen := p.td.BitLen(); tdlen > 100 {
		return fmt.Errorf("too large total difficulty: bitlen %d", tdlen)
	}
	return nil
}

func (p *Peer) readStatus68(networkID uint64, status *StatusPacket68, genesis common.Hash, forkFilter forkid.Filter) error {
	if err := p.readStatusMsg(status); err != nil {
		return err
	}
	if status.NetworkID != networkID {
		return fmt.Errorf("%w: %d (!= %d)", errNetworkIDMismatch, status.NetworkID, networkID)
	}
	if uint(status.ProtocolVersion) != p.version {
		return fmt.Errorf("%w: %d (!= %d)", errProtocolVersionMismatch, status.ProtocolVersion, p.version)
	}
	if status.Genesis != genesis {
		return fmt.Errorf("%w: %x (!= %x)", errGenesisMismatch, status.Genesis, genesis)
	}
	if err := forkFilter(status.ForkID); err != nil {
		return fmt.Errorf("%w: %v", errForkIDRejected, err)
	}
	return nil
}

func handleNewBlockhashes(backend Backend, msg Decoder, peer *Peer) error {
	// A batch of new block announcements just arrived
	ann := new(NewBlockHashesPacket)
	if err := msg.Decode(ann); err != nil {
		return fmt.Errorf("%w: message %v: %v", errDecode, msg, err)
	}
	if len(*ann) > maxNewBlockHashes {
		return fmt.Errorf("too many block announcements: %d > %d", len(*ann), maxNewBlockHashes)
	}
	// Mark the hashes as present at the remote node
	for _, block := range *ann {
		peer.markBlock(block.Hash)
	}
	// Deliver them all to the backend for queuing
	return backend.Handle(peer, ann)
}

func handleNewBlock(backend Backend, msg Decoder, peer *Peer) error {
	// Retrieve and decode the propagated block
	ann := new(NewBlockPacket)
	if err := msg.Decode(ann); err != nil {
		return fmt.Errorf("%w: message %v: %v", errDecode, msg, err)
	}
	if err := ann.sanityCheck(); err != nil {
		return err
	}
	if hash := types.CalcUncleHash(ann.Block.Uncles()); hash != ann.Block.UncleHash() {
		log.Warn("Propagated block has invalid uncles", "have", hash, "exp", ann.Block.UncleHash())
		return nil // TODO(karalabe): return error eventually, but wait a few releases
	}
	if hash := types.DeriveSha(ann.Block.Transactions(), trie.NewStackTrie(nil)); hash != ann.Block.TxHash() {
		log.Warn("Propagated block has invalid body", "have", hash, "exp", ann.Block.TxHash())
		return nil // TODO(karalabe): return error eventually, but wait a few releases
	}
	ann.Block.ReceivedAt = time.Now()
	ann.Block.ReceivedFrom = peer

	// Mark the peer as owning the block
	peer.markBlock(ann.Block.Hash())

	return backend.Handle(peer, ann)
}

func handleGetReceipts68(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the block receipts retrieval message
	var query GetReceiptsPacket69
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response := ServiceGetReceiptsQuery68(backend.Chain(), query.GetReceiptsRequest)
	return peer.ReplyReceiptsRLP68(query.RequestId, response)
}

// ServiceGetReceiptsQuery68 assembles the response to a receipt query in the eth/68 encoding.
// It is exposed to allow external packages to test protocol behavior.
func ServiceGetReceiptsQuery68(chain *core.BlockChain, query GetReceiptsRequest) []rlp.RawValue {
	// Gather state data until the fetch or network limits is reached
	var (
		bytes    int
		receipts []rlp.RawValue
	)
	for lookups, hash := range query {
		if bytes >= softResponseLimit || len(receipts) >= maxReceiptsServe ||
			lookups >= 2*maxReceiptsServe {
			break
		}
		// Retrieve the requested block's receipts
		results := chain.GetReceiptsRLP(hash)
		if results == nil {
			// If we don't have this block (or it isn't an empty-receipts block), stop serving.
			if header := chain.GetHeaderByHash(hash); header == nil || header.ReceiptHash != types.EmptyRootHash {
				break
			}
			results = rlp.EmptyList
		} else {
			body := chain.GetBodyRLP(hash)
			if body == nil {
				break // The block body is missing, stop serving.
			}
			var err error
			results, err = blockReceiptsToNetwork68(results, body)
			if err != nil {
				log.Error("Error in block receipts conversion", "hash", hash, "err", err)
				break
			}
		}
		receipts = append(receipts, results)
		bytes += len(results)
	}
	return receipts
}

func handleReceipts68(backend Backend, msg Decoder, peer *Peer) error {
	// A batch of receipts arrived to one of our previous requests
	res := new(ReceiptsPacket68)
	if err := msg.Decode(res); err != nil {
		return err
	}
	tresp := tracker.Response{ID: res.RequestId, MsgCode: ReceiptsMsg, Size: len(res.List)}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}
	// Assign temporary hashing buffer to each list item, the same buffer is shared
	// between all receipt list instances.
	buffers := new(receiptBuffers68)
	for i := range res.List {
		res.List[i].buf = buffers
	}
	metadata := func() interface{} {
		hasher := trie.NewStackTrie(nil)
		hashes := make([]common.Hash, len(res.List))
		for i := range res.List {
			hashes[i] = types.DeriveSha(res.List[i], hasher)
		}
		return hashes
	}
	var enc ReceiptsRLPResponse
	for i := range res.List {
		enc = append(enc, res.List[i].EncodeForStorage())
	}
	return peer.dispatchResponse(&Response{
		id:   res.RequestId,
		code: ReceiptsMsg,
		Res:  &enc,
	}, metadata)
}

// ReplyReceiptsRLP68 is the eth/68 response to GetReceipts.
func (p *Peer) ReplyReceiptsRLP68(id uint64, receipts []rlp.RawValue) error {
	return p2p.Send(p.rw, ReceiptsMsg, &ReceiptsRLPPacket68{
		RequestId:           id,
		ReceiptsRLPResponse: receipts,
	})
}

// receipt68 is the representation of receipts for the eth/68 network encoding.
type receipt68 struct {
	TxType            byte
	PostStateOrStatus []byte
	GasUsed           uint64
	Logs              rlp.RawValue
}

// decode68 parses a receipt in the eth/68 network encoding.
func (r *receipt68) decode68(buf *receiptBuffers68, s *rlp.Stream) error {
	k, size, err := s.Kind()
	if err != nil {
		return err
	}
	*r = receipt68{}
	if k == rlp.List {
		// Legacy receipt.
		return r.decodeInnerList(s, true)
	}
	// Typed receipt.
	if size < 2 || size > maxReceiptSize {
		return fmt.Errorf("invalid receipt size %d", size)
	}
	buf.tmp.Reset()
	buf.tmp.Grow(int(size))
	payload := buf.tmp.Bytes()[:int(size)]
	if err := s.ReadBytes(payload); err != nil {
		return err
	}
	r.TxType = payload[0]
	s2 := rlp.NewStream(bytes.NewReader(payload[1:]), 0)
	return r.decodeInnerList(s2, true)
}

// decodeDatabase parses a receipt in the basic database encoding.
func (r *receipt68) decodeDatabase(txType byte, s *rlp.Stream) error {
	*r = receipt68{TxType: txType}
	return r.decodeInnerList(s, false)
}

func (r *receipt68) decodeInnerList(s *rlp.Stream, readBloom bool) error {
	_, err := s.List()
	if err != nil {
		return err
	}
	r.PostStateOrStatus, err = s.Bytes()
	if err != nil {
		return fmt.Errorf("invalid postStateOrStatus: %w", err)
	}
	r.GasUsed, err = s.Uint64()
	if err != nil {
		return fmt.Errorf("invalid gasUsed: %w", err)
	}
	if readBloom {
		var b types.Bloom
		if err := s.ReadBytes(b[:]); err != nil {
			return fmt.Errorf("invalid bloom: %v", err)
		}
	}
	r.Logs, err = s.Raw()
	if err != nil {
		return fmt.Errorf("invalid logs: %w", err)
	}
	return s.ListEnd()
}

// encodeForStorage produces the storage encoding, i.e. the result matches
// the RLP encoding of types.ReceiptForStorage.
func (r *receipt68) encodeForStorage(w *rlp.EncoderBuffer) {
	list := w.List()
	w.WriteBytes(r.PostStateOrStatus)
	w.WriteUint64(r.GasUsed)
	w.Write(r.Logs)
	w.ListEnd(list)
}

// encodeForNetwork68 produces the eth/68 network protocol encoding of a receipt.
// Note this recomputes the bloom filter of the receipt.
func (r *receipt68) encodeForNetwork68(buf *receiptBuffers68, w *rlp.EncoderBuffer) {
	writeInner := func(w *rlp.EncoderBuffer) {
		list := w.List()
		w.WriteBytes(r.PostStateOrStatus)
		w.WriteUint64(r.GasUsed)
		bloom := r.bloom(&buf.bloom)
		w.WriteBytes(bloom[:])
		w.Write(r.Logs)
		w.ListEnd(list)
	}
	if r.TxType == 0 {
		writeInner(w)
	} else {
		buf.tmp.Reset()
		buf.tmp.WriteByte(r.TxType)
		buf.enc.Reset(&buf.tmp)
		writeInner(&buf.enc)
		buf.enc.Flush()
		w.WriteBytes(buf.tmp.Bytes())
	}
}

// encodeForHash encodes a receipt for the block receiptsRoot derivation.
func (r *receipt68) encodeForHash(buf *receiptBuffers68, out *bytes.Buffer) {
	// For typed receipts, add the tx type.
	if r.TxType != 0 {
		out.WriteByte(r.TxType)
	}
	// Encode list = [postStateOrStatus, gasUsed, bloom, logs].
	w := &buf.enc
	w.Reset(out)
	l := w.List()
	w.WriteBytes(r.PostStateOrStatus)
	w.WriteUint64(r.GasUsed)
	bloom := r.bloom(&buf.bloom)
	w.WriteBytes(bloom[:])
	w.Write(r.Logs)
	w.ListEnd(l)
	w.Flush()
}

// bloom computes the bloom filter of the receipt.
func (r *receipt68) bloom(buffer *[6]byte) types.Bloom {
	return (&Receipt{Logs: r.Logs}).bloom(buffer)
}

type receiptBuffers68 struct {
	enc   rlp.EncoderBuffer
	bloom [6]byte
	tmp   bytes.Buffer
}

// ReceiptList68 is a block receipt list as downloaded by eth/68.
// This also implements types.DerivableList for validation purposes.
type ReceiptList68 struct {
	buf   *receiptBuffers68
	items []receipt68
}

// NewReceiptList68 creates a receipt list.
// This is slow, and exists for testing purposes.
func NewReceiptList68(trs []*types.Receipt) *ReceiptList68 {
	rl := &ReceiptList68{items: make([]receipt68, len(trs))}
	for i, tr := range trs {
		r := newReceipt(tr)
		rl.items[i] = receipt68{TxType: r.TxType, PostStateOrStatus: r.PostStateOrStatus, GasUsed: r.GasUsed, Logs: r.Logs}
	}
	return rl
}

func (rl *ReceiptList68) buffers() *receiptBuffers68 {
	if rl.buf == nil {
		rl.buf = new(receiptBuffers68)
	}
	return rl.buf
}

// EncodeForStorage encodes the receipts for storage into the database.
func (rl *ReceiptList68) EncodeForStorage() rlp.RawValue {
	var out bytes.Buffer
	w := &rl.buffers().enc
	w.Reset(&out)
	outer := w.List()
	for i := range rl.items {
		rl.items[i].encodeForStorage(w)
	}
	w.ListEnd(outer)
	w.Flush()
	return out.Bytes()
}

// Len implements types.DerivableList.
func (rl *ReceiptList68) Len() int {
	return len(rl.items)
}

// EncodeIndex implements types.DerivableList.
func (rl *ReceiptList68) EncodeIndex(i int, out *bytes.Buffer) {
	rl.items[i].encodeForHash(rl.buffers(), out)
}

// DecodeRLP decodes a list of receipts from the network format.
func (rl *ReceiptList68) DecodeRLP(s *rlp.Stream) error {
	buf := rl.buffers()
	if _, err := s.List(); err != nil {
		return err
	}
	for i := 0; s.MoreDataInList(); i++ {
		var item receipt68
		if err := item.decode68(buf, s); err != nil {
			return fmt.Errorf("receipt %d: %v", i, err)
		}
		rl.items = append(rl.items, item)
	}
	return s.ListEnd()
}

// EncodeRLP encodes the list into the network format of eth/68.
func (rl *ReceiptList68) EncodeRLP(_w io.Writer) error {
	buf := rl.buffers()
	w := rlp.NewEncoderBuffer(_w)
	outer := w.List()
	for i := range rl.items {
		rl.items[i].encodeForNetwork68(buf, &w)
	}
	w.ListEnd(outer)
	return w.Flush()
}

// blockReceiptsToNetwork68 re-encodes the stored receipts of a block for eth/68.
func blockReceiptsToNetwork68(blockReceipts, blockBody rlp.RawValue) ([]byte, error) {
	txTypesIter, err := txTypesInBody(blockBody)
	if err != nil {
		return nil, fmt.Errorf("invalid block body: %v", err)
	}
	nextTxType, stopTxTypes := iter.Pull(txTypesIter)
	defer stopTxTypes()

	var (
		out bytes.Buffer
		buf receiptBuffers68
	)
	blockReceiptIter, _ := rlp.NewListIterator(blockReceipts)
	innerReader := bytes.NewReader(nil)
	innerStream := rlp.NewStream(innerReader, 0)
	w := rlp.NewEncoderBuffer(&out)
	outer := w.List()
	for i := 0; blockReceiptIter.Next(); i++ {
		content := blockReceiptIter.Value()
		innerReader.Reset(content)
		innerStream.Reset(innerReader, uint64(len(content)))
		var r receipt68
		txType, _ := nextTxType()
		if err := r.decodeDatabase(txType, innerStream); err != nil {
			return nil, fmt.Errorf("invalid database receipt %d: %v", i, err)
		}
		r.encodeForNetwork68(&buf, &w)
	}
	w.ListEnd(outer)
	w.Flush()
	return out.Bytes(), nil
}

// Head retrieves the current head hash and total difficulty of the peer.
func (p *Peer) Head() (hash common.Hash, td *big.Int) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	copy(hash[:], p.head[:])
	return hash, new(big.Int).Set(p.td)
}

// SetHead updates the head hash and total difficulty of the peer.
func (p *Peer) SetHead(hash common.Hash, td *big.Int) {
	p.lock.Lock()
	defer p.lock.Unlock()

	copy(p.head[:], hash[:])
	p.td.Set(td)
}

// KnownBlock returns whether peer is known to already have a block.
func (p *Peer) KnownBlock(hash common.Hash) bool {
	return p.knownBlocks.Contains(hash)
}

// markBlock marks a block as known for the peer, ensuring that the block will
// never be propagated to this particular peer.
func (p *Peer) markBlock(hash common.Hash) {
	// If we reached the memory allowance, drop a previously known block hash
	p.knownBlocks.Add(hash)
}

// SendNewBlockHashes announces the availability of a number of blocks through
// a hash notification.
func (p *Peer) SendNewBlockHashes(hashes []common.Hash, numbers []uint64) error {
	// Mark all the block hashes as known, but ensure we don't overflow our limits
	p.knownBlocks.Add(hashes...)

	request := make(NewBlockHashesPacket, len(hashes))
	for i := 0; i < len(hashes); i++ {
		request[i].Hash = hashes[i]
		request[i].Number = numbers[i]
	}
	return p2p.Send(p.rw, NewBlockHashesMsg, request)
}

// AsyncSendNewBlockHash queues the availability of a block for propagation to a
// remote peer. If the peer's broadcast queue is full, the event is silently
// dropped.
func (p *Peer) AsyncSendNewBlockHash(block *types.Block) {
	select {
	case p.queuedBlockAnns <- block:
		// Mark all the block hash as known, but ensure we don't overflow our limits
		p.knownBlocks.Add(block.Hash())
	default:
		p.Log().Debug("Dropping block announcement", "number", block.NumberU64(), "hash", block.Hash())
	}
}

// SendNewBlock propagates an entire block to a remote peer.
func (p *Peer) SendNewBlock(block *types.Block, td *big.Int) error {
	// Mark all the block hash as known, but ensure we don't overflow our limits
	p.knownBlocks.Add(block.Hash())
	return p2p.Send(p.rw, NewBlockMsg, &NewBlockPacket{
		Block:    block,
		TD:       td,
		Sidecars: block.Sidecars(),
	})
}

// AsyncSendNewBlock queues an entire block for propagation to a remote peer. If
// the peer's broadcast queue is full, the event is silently dropped.
func (p *Peer) AsyncSendNewBlock(block *types.Block, td *big.Int) {
	select {
	case p.queuedBlocks <- &blockPropagation{block: block, td: td}:
		// Mark all the block hash as known, but ensure we don't overflow our limits
		p.knownBlocks.Add(block.Hash())
	default:
		p.Log().Debug("Dropping block propagation", "number", block.NumberU64(), "hash", block.Hash())
	}
}

// ##
