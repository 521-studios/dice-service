package fairness

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const luckPrefix = "LUCK#d"

// Luck is how one user's digital dice of one size have fallen. It's about
// the user's luck, never whether the dice are fair: everyone's come from the
// same generator, and among many users some will look extreme by chance.
type Luck struct {
	Sides    int     `json:"sides"`
	N        int     `json:"n"`
	Faces    []int   `json:"faces"`
	Average  float64 `json:"average"`
	Expected float64 `json:"expected_average"`
	// Absent while n is under 5 times the sides, as the daily job's tests are.
	LuckierThanPct *float64   `json:"luckier_than_pct,omitempty"`
	Tests          *LuckTests `json:"tests,omitempty"`
}

// LuckTests are the daily job's tests of the counts, on one user's.
type LuckTests struct {
	ChiSquared Test `json:"chi_squared"`
	KS         Test `json:"ks"`
}

// RecordLuck adds a roll's digital dice to sub's running counts, one item per
// die size: USER#<sub> / LUCK#d<sides>. The daily job never reads them.
func (r *Recorder) RecordLuck(ctx context.Context, sub string, dice []Die) error {
	groups := map[int]map[int]int{}
	for _, d := range dice {
		if d.Device != "" || d.Sides < 2 { // a d1 has no luck in it
			continue
		}
		if groups[d.Sides] == nil {
			groups[d.Sides] = map[int]int{}
		}
		groups[d.Sides][d.Face]++
	}
	for sides, faces := range groups {
		if err := r.add(ctx, "USER#"+sub, luckPrefix+strconv.Itoa(sides), faces); err != nil {
			return fmt.Errorf("fairness: count luck d%d: %w", sides, err)
		}
	}
	return nil
}

// Luck is sub's counts for every die size they've rolled (d2 up), smallest first.
func (r *Recorder) Luck(ctx context.Context, sub string) ([]Luck, error) {
	in := &dynamodb.QueryInput{
		TableName:              aws.String(r.table),
		KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :luck)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":   &types.AttributeValueMemberS{Value: "USER#" + sub},
			":luck": &types.AttributeValueMemberS{Value: luckPrefix},
		},
	}
	all := []Luck{}
	for {
		out, err := r.db.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("fairness: luck: %w", err)
		}
		for _, it := range out.Items {
			sides, err := strconv.Atoi(strings.TrimPrefix(str(it["sk"]), luckPrefix))
			if err != nil {
				return nil, fmt.Errorf("fairness: luck: %w", err)
			}
			faces, err := dayFaces(it, sides)
			if err != nil { // its text names the user, so it isn't passed on
				return nil, fmt.Errorf("fairness: luck d%d: bad count", sides)
			}
			all = append(all, luck(faces, sides))
		}
		if len(out.LastEvaluatedKey) == 0 {
			sort.Slice(all, func(a, b int) bool { return all[a].Sides < all[b].Sides })
			return all, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

func luck(faces []int, sides int) Luck {
	c := counts(faces, sides)
	l := Luck{Sides: sides, N: c.N, Faces: faces, Expected: float64(sides+1) / 2}
	if c.N == 0 {
		return l
	}
	sum := 0
	for i, f := range faces {
		sum += (i + 1) * f
	}
	l.Average = float64(sum) / float64(c.N)
	if c.Tests != nil {
		// The average of n fair rolls is close to normal, variance (s²-1)/12n.
		z := (l.Average - l.Expected) / math.Sqrt(float64(sides*sides-1)/12/float64(c.N))
		pct := 50 * math.Erfc(-z/math.Sqrt2)
		l.LuckierThanPct = &pct
		l.Tests = &LuckTests{ChiSquared: c.Tests.ChiSquared, KS: c.Tests.KS}
	}
	return l
}
