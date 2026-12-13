package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
	bolt "go.etcd.io/bbolt"
)

func main() {
	var (
		dbPath string
		bucket string
		key    string
		out    string
	)

	openDB := func() (*bolt.DB, error) {
		db, err := bolt.Open(dbPath, 0o600, &bolt.Options{
			ReadOnly: true,
			Timeout:  2 * time.Second,
		})
		if err != nil {
			return nil, fmt.Errorf("open %s: %w (is the server holding the lock?)", dbPath, err)
		}
		return db, nil
	}

	root := &cobra.Command{
		Use:   "cachedump",
		Short: "Inspect the account-connect bbolt cache",
	}
	root.PersistentFlags().StringVar(&dbPath, "db", "cache.db", "path to the bbolt file")

	bucketsCmd := &cobra.Command{
		Use:   "buckets",
		Short: "List buckets and their key counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDB()
			if err != nil {
				return err
			}
			defer db.Close()
			return db.View(func(tx *bolt.Tx) error {
				return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
					fmt.Fprintf(cmd.OutOrStdout(), "%-30s %d\n", name, b.Stats().KeyN)
					return nil
				})
			})
		},
	}

	dumpCmd := &cobra.Command{
		Use:   "dump",
		Short: "Dump a bucket (or one key) as JSON",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDB()
			if err != nil {
				return err
			}
			defer db.Close()

			var w io.Writer = cmd.OutOrStdout()
			if out != "" {
				f, err := os.Create(out)
				if err != nil {
					return err
				}
				defer f.Close()
				w = f
			}

			result := map[string]any{}
			corrupt := map[string]string{}

			err = db.View(func(tx *bolt.Tx) error {
				b := tx.Bucket([]byte(bucket))
				if b == nil {
					return fmt.Errorf("bucket %q not found (try `cachedump buckets`)", bucket)
				}
				add := func(k, v []byte) {
					if json.Valid(v) {
						// copy: bbolt memory is only valid inside the tx
						result[string(k)] = json.RawMessage(append([]byte(nil), v...))
					} else {
						corrupt[string(k)] = string(v)
					}
				}
				if key != "" {
					v := b.Get([]byte(key))
					if v == nil {
						return fmt.Errorf("key %q not found in %q", key, bucket)
					}
					add([]byte(key), v)
					return nil
				}
				return b.ForEach(func(k, v []byte) error {
					if v != nil { // nil value = nested bucket
						add(k, v)
					}
					return nil
				})
			})
			if err != nil {
				return err
			}

			payload := map[string]any{
				"bucket":  bucket,
				"count":   len(result),
				"entries": result,
			}
			if len(corrupt) > 0 {
				payload["_corrupt"] = corrupt
			}
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			return enc.Encode(payload)
		},
	}
	dumpCmd.Flags().StringVarP(&bucket, "bucket", "b", "asset_metadata", "bucket to dump")
	dumpCmd.Flags().StringVarP(&key, "key", "k", "", "dump a single key only")
	dumpCmd.Flags().StringVarP(&out, "out", "o", "", "write to file instead of stdout")

	root.AddCommand(bucketsCmd, dumpCmd)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
