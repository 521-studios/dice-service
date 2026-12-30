// Command forget lists everything the dice service's table holds about one
// person, and with -delete removes it (521-architect delete-my-data.md):
//
//	AWS_PROFILE=… go run ./cmd/forget -table dice-service-staging -sub <sub>
//
// Listing prints the rows as JSON on stdout, which is also the copy a person
// can ask for, and a count of each kind on stderr. -delete prints only the
// counts. It can be run again after a failure; a finished one finds nothing.
//
// The public fairness totals (STATS#, SEQ#) name nobody and stay. So do the
// face counts of a Pixel the person has since released: nothing links them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func main() {
	table := flag.String("table", "", "DynamoDB table")
	sub := flag.String("sub", "", "the person's principal id")
	del := flag.Bool("delete", false, "delete the rows; without it nothing is changed")
	flag.Parse()
	if *table == "" || *sub == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	if err := forget(ctx, dynamodb.NewFromConfig(cfg), *table, *sub, *del, os.Stdout, os.Stderr); err != nil {
		log.Fatal(err)
	}
}

// DB is the DynamoDB calls forget makes.
type DB interface {
	Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
	DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
}

type item = map[string]types.AttributeValue

func forget(ctx context.Context, db DB, table, sub string, del bool, stdout, stderr io.Writer) error {
	items, err := find(ctx, db, table, sub)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, it := range items {
		counts[kind(it)]++
	}
	fmt.Fprintf(stderr, "sub %s: found %d %v\n", sub, len(items), counts)
	if !del {
		return list(items, stdout)
	}
	// ponytail: one row at a time; use BatchWriteItem if anyone has too many
	// rolls to wait for.
	for i, it := range items {
		in := &dynamodb.DeleteItemInput{TableName: aws.String(table), Key: item{"pk": it["pk"], "sk": it["sk"]}}
		if kind(it) == "DEVICE" { // released and registered by someone else since the scan
			in.ConditionExpression = aws.String("attribute_not_exists(pk) OR #o = :sub")
			in.ExpressionAttributeNames = map[string]string{"#o": "owner"}
			in.ExpressionAttributeValues = item{":sub": it["owner"]}
		}
		if _, err := db.DeleteItem(ctx, in); err != nil {
			return fmt.Errorf("deleted %d of %d, then a %s row failed; run it again: %w", i, len(items), kind(it), err)
		}
	}
	fmt.Fprintf(stderr, "sub %s: deleted %d\n", sub, len(items))
	return nil
}

// find returns sub's rows in the order to delete them: the webhook token
// first, so no more rolls come in through it, and the device locks last,
// because they're how a second run knows whose DEVSTATS# rows are whose.
// ponytail: a full-table scan, as the daily fairness job does.
func find(ctx context.Context, db DB, table, sub string) ([]item, error) {
	in := &dynamodb.ScanInput{
		TableName:                aws.String(table),
		ConsistentRead:           aws.Bool(true),
		FilterExpression:         aws.String("pk = :user OR #o = :sub OR begins_with(pk, :stats)"),
		ExpressionAttributeNames: map[string]string{"#o": "owner"}, // HOOK# and DEVICE# rows
		ExpressionAttributeValues: item{
			":user":  &types.AttributeValueMemberS{Value: "USER#" + sub},
			":sub":   &types.AttributeValueMemberS{Value: sub},
			":stats": &types.AttributeValueMemberS{Value: "DEVSTATS#"},
		},
	}
	var hooks, rows, stats, locks []item
	owned := map[string]bool{} // pixel ids
	for {
		out, err := db.Scan(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		for _, it := range out.Items {
			switch kind(it) {
			case "HOOK":
				hooks = append(hooks, it)
			case "DEVICE":
				locks = append(locks, it)
				owned[strings.TrimPrefix(str(it["pk"]), "DEVICE#")] = true
			case "DEVSTATS":
				stats = append(stats, it)
			default:
				rows = append(rows, it)
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
	stats = slices.DeleteFunc(stats, func(it item) bool { return !owned[statsPixel(str(it["pk"]))] })
	return slices.Concat(hooks, rows, stats, locks), nil
}

// statsPixel is the pixel id in DEVSTATS#<pixel_id>#d<sides>.
func statsPixel(pk string) string {
	id := strings.TrimPrefix(pk, "DEVSTATS#")
	return id[:max(strings.LastIndex(id, "#d"), 0)]
}

// kind names a row by its key, without the person or the id: USER/ROLL,
// USER/LUCK, USER/DEVICE, USER/HOOK, HOOK, DEVICE or DEVSTATS.
func kind(it item) string {
	k, _, _ := strings.Cut(str(it["pk"]), "#")
	if k == "USER" {
		sk, _, _ := strings.Cut(str(it["sk"]), "#")
		k += "/" + sk
	}
	return k
}

func list(items []item, w io.Writer) error {
	all := make([]map[string]any, 0, len(items))
	for _, it := range items {
		m, err := plain(it)
		if err != nil {
			return fmt.Errorf("%s row: %w", kind(it), err)
		}
		if doc, ok := m["doc"].(string); ok && json.Valid([]byte(doc)) { // a roll, stored as JSON text
			m["doc"] = json.RawMessage(doc)
		}
		all = append(all, m)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(all)
}

// plain turns a row into what encoding/json can write. The service stores
// only these types in a person's rows; another is an error, so a copy is
// never quietly missing something.
func plain(it item) (map[string]any, error) {
	m := map[string]any{}
	for k, v := range it {
		switch v := v.(type) {
		case *types.AttributeValueMemberS:
			m[k] = v.Value
		case *types.AttributeValueMemberN:
			m[k] = json.Number(v.Value)
		case *types.AttributeValueMemberM:
			sub, err := plain(v.Value)
			if err != nil {
				return nil, err
			}
			m[k] = sub
		default:
			return nil, errors.New("attribute " + k + " has a type this command can't print")
		}
	}
	return m, nil
}

func str(v types.AttributeValue) string {
	s, _ := v.(*types.AttributeValueMemberS)
	if s == nil {
		return ""
	}
	return s.Value
}
