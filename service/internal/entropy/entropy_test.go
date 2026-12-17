package entropy

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake honours only the exact expressions pop uses: a changed expression
// stops being enforced, so the tests fail.
type fake struct {
	chunks  map[string][]byte // sk -> bytes
	ghosts  []string          // sks Query still lists after they're gone (another pop won)
	level   int
	queries int
	err     error
}

func (f *fake) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.queries++
	if f.err != nil {
		return nil, f.err
	}
	if aws.ToString(in.KeyConditionExpression) != "pk = :pk" || in.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value != ChunkPK || !aws.ToBool(in.ScanIndexForward) {
		return &dynamodb.QueryOutput{}, nil
	}
	sks := append([]string{}, f.ghosts...)
	for sk := range f.chunks {
		sks = append(sks, sk)
	}
	sort.Strings(sks)
	if n := int(aws.ToInt32(in.Limit)); n > 0 && len(sks) > n {
		sks = sks[:n]
	}
	out := &dynamodb.QueryOutput{}
	for _, sk := range sks {
		out.Items = append(out.Items, map[string]types.AttributeValue{
			"pk": &types.AttributeValueMemberS{Value: ChunkPK}, "sk": &types.AttributeValueMemberS{Value: sk},
			"bytes": &types.AttributeValueMemberB{Value: append([]byte{}, f.chunks[sk]...)},
		})
	}
	return out, nil
}

func (f *fake) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	del, up := in.TransactItems[0].Delete, in.TransactItems[1].Update
	sk := del.Key["sk"].(*types.AttributeValueMemberS).Value
	if _, ok := f.chunks[sk]; !ok && aws.ToString(del.ConditionExpression) == "attribute_exists(pk)" {
		return nil, &types.TransactionCanceledException{}
	}
	delete(f.chunks, sk)
	if aws.ToString(up.UpdateExpression) == "ADD #level :minus" && up.ExpressionAttributeNames["#level"] == "level" &&
		up.Key["pk"].(*types.AttributeValueMemberS).Value == LevelPK {
		n, _ := strconv.Atoi(up.ExpressionAttributeValues[":minus"].(*types.AttributeValueMemberN).Value)
		f.level += n
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func roll(p *Pool, sides, n int) (faces []int, quantum int) {
	d := p.Draw(context.Background())
	defer d.Done()
	for range n {
		faces = append(faces, d.Roll(sides))
	}
	return faces, d.Quantum()
}

func TestPopsOldestAndUsesEachByteOnce(t *testing.T) {
	// Words 0x0000.. map to faces word%6+1 on a d6.
	f := &fake{chunks: map[string][]byte{"02": {0, 2, 0, 3}, "01": {0, 0, 0, 1, 7}}, level: 2}
	p := NewPool(f, "t")
	faces, q := roll(p, 6, 1)
	if faces[0] != 1 || q != 1 || f.level != 1 {
		t.Fatalf("first roll: faces %v quantum %d level %d; want oldest chunk's first word (face 1), 1 quantum, level 1", faces, q, f.level)
	}
	// The next request carries on in the same chunk, drops its odd byte, then pops "02".
	faces, q = roll(p, 6, 3)
	if want := []int{2, 3, 4}; faces[0] != want[0] || faces[1] != want[1] || faces[2] != want[2] || q != 3 || f.level != 0 {
		t.Fatalf("faces %v quantum %d level %d; want %v, 3, 0", faces, q, f.level, want)
	}
}

func TestEmptyPoolFallsBackAndBacksOff(t *testing.T) {
	f := &fake{chunks: map[string][]byte{}}
	p := NewPool(f, "t")
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	if _, q := roll(p, 20, 5); q != 0 || f.queries != 1 {
		t.Fatalf("quantum %d queries %d; want 0 quantum and one query for five dice", q, f.queries)
	}
	f.chunks["01"] = []byte{0, 4}
	if _, q := roll(p, 20, 1); q != 0 || f.queries != 1 {
		t.Fatalf("within the backoff: quantum %d queries %d; want no query", q, f.queries)
	}
	now = now.Add(p.backoff)
	if faces, q := roll(p, 20, 1); q != 1 || faces[0] != 5 {
		t.Fatalf("after the backoff: faces %v quantum %d; want the pool's face 5", faces, q)
	}
}

func TestQueryErrorFallsBackAndBacksOff(t *testing.T) {
	f := &fake{err: errors.New("throttled")}
	p := NewPool(f, "t")
	if _, q := roll(p, 6, 3); q != 0 || f.queries != 1 {
		t.Fatalf("quantum %d queries %d; want csprng dice and one query", q, f.queries)
	}
}

func TestLostChunkTriesNext(t *testing.T) {
	f := &fake{chunks: map[string][]byte{"02": {0, 1}}, ghosts: []string{"01"}, level: 1}
	faces, q := roll(NewPool(f, "t"), 6, 1)
	if q != 1 || faces[0] != 2 || f.level != 0 {
		t.Fatalf("faces %v quantum %d level %d; want chunk 02 (face 2) after losing 01", faces, q, f.level)
	}
}

func TestDryMidDieIsCSPRNG(t *testing.T) {
	// 0xFFFF is rejected on a d1000; the pool then runs dry, so the die is csprng.
	f := &fake{chunks: map[string][]byte{"01": {0xff, 0xff}}}
	faces, q := roll(NewPool(f, "t"), 1000, 1)
	if q != 0 || faces[0] < 1 || faces[0] > 1000 || len(f.chunks) != 0 {
		t.Fatalf("faces %v quantum %d chunks left %d; want a csprng face and the chunk spent", faces, q, len(f.chunks))
	}
}

func TestConcurrentDrawsNeverShareBytes(t *testing.T) {
	f := &fake{chunks: map[string][]byte{"01": {0, 0, 0, 0}, "02": {0, 1, 0, 1}}}
	p := NewPool(f, "t")
	a, b := p.Draw(context.Background()), p.Draw(context.Background())
	if a.Roll(6) != 1 || b.Roll(6) != 2 {
		t.Fatal("two live draws must pop separate chunks")
	}
	a.Done()
	b.Done() // slot is full: b's leftover is dropped, never handed out twice
	c := p.Draw(context.Background())
	defer c.Done()
	if got := c.Roll(6); got != 1 {
		t.Fatalf("next draw got %d; want a's leftover word (face 1)", got)
	}
	if c.Roll(6); c.Quantum() != 1 {
		t.Fatalf("pool is empty after a's leftover; quantum %d, want 1", c.Quantum())
	}
}

func TestNilDBIsCSPRNG(t *testing.T) {
	if _, q := roll(NewPool(nil, ""), 6, 3); q != 0 {
		t.Fatalf("quantum %d; want 0", q)
	}
}
