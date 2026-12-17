// Package entropy is the request side of the quantum pool: rolls pop ANU
// chunks from DynamoDB and use each byte once, through the same rejection
// sampler as crypto/rand. When the pool is empty or DynamoDB fails, dice fall
// back to crypto/rand and are counted as csprng; a roll is never blocked.
//
// Items: chunks are pk=ENTROPY, sk=<ulid>, bytes=<B>; oldest first. The level
// counter is pk=ENTROPY_LEVEL, sk=LEVEL, level=<N>; every pop subtracts 1 in
// the same transaction as its delete, and the refill (stream-triggered) adds.
package entropy

import (
	"context"
	"encoding/binary"
	"errors"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/521studios/dice-service/internal/dice"
)

const (
	ChunkPK = "ENTROPY"
	LevelPK = "ENTROPY_LEVEL"
	LevelSK = "LEVEL"
)

type DB interface {
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

// Pool hands each request a Draw. The instance's partly used chunk lives in
// a one-slot channel between requests, so there's no lock: a request takes
// it if it's there and puts it back when done.
type Pool struct {
	db      DB
	table   string
	now     func() time.Time
	backoff time.Duration
	timeout time.Duration
	state   chan state
}

// state is what carries over between requests on one instance.
type state struct {
	buf  []byte    // unused bytes of the current chunk
	idle time.Time // don't try to pop before this (pool was empty or failing)
}

// NewPool returns a pool; a nil db makes every die csprng.
func NewPool(db DB, table string) *Pool {
	p := &Pool{db: db, table: table, now: time.Now, backoff: time.Minute, timeout: 300 * time.Millisecond, state: make(chan state, 1)}
	p.state <- state{}
	return p
}

// Draw takes the instance's chunk for one request. Call Done when the roll
// is finished, to hand back what's left of it.
func (p *Pool) Draw(ctx context.Context) *Draw {
	d := &Draw{p: p, ctx: ctx}
	select {
	case d.st = <-p.state:
	default: // another request on this instance holds it: pop our own
	}
	return d
}

// Draw is a dice.Source for one request. Not safe for concurrent use.
type Draw struct {
	p       *Pool
	ctx     context.Context
	st      state
	quantum int
	dry     bool // stop popping for the rest of this request
}

// Quantum is the number of dice whose accepted word came from the pool.
func (d *Draw) Quantum() int { return d.quantum }

// Done hands the unused bytes back. If another request already returned its
// own, these are dropped: entropy is used once or not at all, never twice.
func (d *Draw) Done() {
	select {
	case d.p.state <- d.st:
	default:
	}
	d.st, d.dry = state{}, true // a second Done or Roll can't hand these out again
}

// Roll draws pool words until one is accepted. A die whose accepted word came
// from the pool is quantum; when the pool runs dry mid-die, the die is
// re-rolled from crypto/rand (the rejected pool words are spent, not reused).
func (d *Draw) Roll(sides int) int {
	for {
		w, ok := d.word()
		if !ok {
			return dice.CryptoSource.Roll(sides)
		}
		if f, ok := dice.FaceFromWord(w, sides); ok {
			d.quantum++
			return f
		}
	}
}

func (d *Draw) word() (uint16, bool) {
	if len(d.st.buf) < 2 {
		if d.dry || d.p.db == nil || d.p.now().Before(d.st.idle) {
			return 0, false
		}
		b, err := d.p.pop(d.ctx)
		switch {
		case err == nil && len(b) >= 2: // ours, even if the caller has since gone away
		case errors.Is(err, errLost), err != nil && d.ctx.Err() != nil:
			// Contention, or the caller went away: not the pool's fault, so
			// no instance backoff, but this request stops popping.
			d.dry = true
			return 0, false
		case err != nil:
			log.Printf("entropy: pop: %v", err)
			fallthrough
		case len(b) < 2:
			d.st.idle = d.p.now().Add(d.p.backoff)
			return 0, false
		}
		d.st.buf = b // an odd byte left from the last chunk is dropped
	}
	w := binary.BigEndian.Uint16(d.st.buf)
	d.st.buf = d.st.buf[2:]
	return w, true
}

var errLost = errors.New("lost every chunk to other pops")

// pop removes the oldest chunk it can win. Winning is the conditional delete:
// a chunk already deleted by another instance fails its condition (or
// conflicts on the level counter), and we try the next one.
func (p *Pool) pop(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	out, err := p.db.Query(ctx, &dynamodb.QueryInput{
		TableName:                 &p.table,
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: ChunkPK}},
		ScanIndexForward:          aws.Bool(true),
		Limit:                     aws.Int32(5),
	})
	if err != nil {
		return nil, err
	}
	if len(out.Items) == 0 {
		return nil, nil
	}
	for _, it := range out.Items {
		_, err := p.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
			{Delete: &types.Delete{
				TableName:           &p.table,
				Key:                 map[string]types.AttributeValue{"pk": it["pk"], "sk": it["sk"]},
				ConditionExpression: aws.String("attribute_exists(pk)"),
			}},
			{Update: &types.Update{
				TableName:                 &p.table,
				Key:                       map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: LevelPK}, "sk": &types.AttributeValueMemberS{Value: LevelSK}},
				UpdateExpression:          aws.String("ADD #level :minus"),
				ExpressionAttributeNames:  map[string]string{"#level": "level"},
				ExpressionAttributeValues: map[string]types.AttributeValue{":minus": &types.AttributeValueMemberN{Value: "-1"}},
			}},
		}})
		var cancelled *types.TransactionCanceledException
		switch {
		case errors.As(err, &cancelled) && lostRace(cancelled):
			continue
		case err != nil:
			return nil, err
		}
		// A chunk too short to give a word is removed anyway, so it can't
		// sit at the head of the pool forever.
		if b, ok := it["bytes"].(*types.AttributeValueMemberB); ok && len(b.Value) >= 2 {
			return b.Value, nil
		}
		sk, _ := it["sk"].(*types.AttributeValueMemberS)
		log.Printf("entropy: dropped malformed chunk %+v", sk)
	}
	return nil, errLost
}

// lostRace reports whether a pop's transaction failed only because another
// pop got there first: the chunk was gone, or the level item was mid-update.
// Any other reason (validation, throughput) is a real error.
func lostRace(e *types.TransactionCanceledException) bool {
	for _, r := range e.CancellationReasons {
		switch aws.ToString(r.Code) {
		case "", "None", "ConditionalCheckFailed", "TransactionConflict":
		default:
			return false
		}
	}
	return true
}
