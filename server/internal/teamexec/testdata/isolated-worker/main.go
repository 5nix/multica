// This worker runs only fixed synthetic scenarios over the broker pipes.
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 || len(os.Environ()) != 0 {
		panic("unexpected arguments or environment")
	}
	out := json.NewEncoder(os.Stdout)
	in := json.NewDecoder(os.Stdin)
	call := func(op, name, data string, ok bool, want string) {
		if err := out.Encode(map[string]string{"op": op, "name": name, "data": data}); err != nil {
			panic(err)
		}
		var reply struct {
			OK   *bool  `json:"ok"`
			Data string `json:"data"`
		}
		if err := in.Decode(&reply); err != nil {
			panic(err)
		}
		if reply.OK == nil || *reply.OK != ok || reply.Data != want {
			panic(fmt.Sprintf("unexpected reply for %s", op))
		}
	}
	expect := func(op, data string, ok bool, want string) {
		call(op, "sample", data, ok, want)
	}
	const summary = `{"goal":"Prepare report","actions":"Edited draft","result":"Checks passed","remaining":"Review draft"}`
	private := []string{"cache", "history", "log"}
	switch os.Args[1] {
	case "resource-a", "resource-b", "resource-ab":
		for _, alias := range []byte(os.Args[1][len("resource-"):]) {
			if _, err := os.Stdout.Write([]byte{alias, '\n'}); err != nil {
				os.Exit(1)
			}
			var size uint32
			if binary.Read(os.Stdin, binary.BigEndian, &size) != nil || size > 1<<20 {
				os.Exit(1)
			}
			hash := sha256.New()
			if _, err := io.CopyN(hash, os.Stdin, int64(size)); err != nil {
				os.Exit(1)
			}
			if _, err := os.Stdout.Write(hash.Sum(nil)); err != nil {
				os.Exit(1)
			}
		}
	case "prepare":
		expect("install", "", true, "")
		expect("write", "uncommitted", true, "")
		for _, op := range private {
			expect(op, "private "+op, true, "")
		}
		call("save_handoff", "", summary, true, "")
		call("save_handoff", "", `{"log":"private log",`+summary[1:], false, "")
	case "handoff", "peer":
		if os.Args[1] == "handoff" {
			call("read_handoff", "", "", true, summary)
			expect("dependency", "", true, "synthetic dependency")
			expect("read", "", true, "uncommitted")
		} else {
			call("read_handoff", "", "", false, "")
			expect("dependency", "", false, "")
			expect("read", "", false, "")
		}
		for _, op := range private {
			expect(op, "", false, "")
		}
	case "resume":
		call("read_handoff", "", "", false, "")
		for _, op := range private {
			expect(op, "", true, "private "+op)
		}
	case "revoked", "lost":
		expect("write", "started", true, "")
		for {
			if err := out.Encode(map[string]string{"op": "read", "name": "sample"}); err != nil {
				panic(err)
			}
			var result struct{ OK *bool }
			if err := in.Decode(&result); err != nil {
				panic(err)
			}
			if !*result.OK {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		expect("write", "late", false, "")
		call("save_handoff", "", summary, false, "")
	case "silent", "trailing":
		expect("write", "started", true, "")
		if os.Args[1] == "trailing" {
			fmt.Println(`{"done":true}`)
			fmt.Println(`{"op":"write","name":"sample","data":"late"}`)
		}
		return
	case "hold", "fail":
		expect("write", "started", true, "")
		if os.Args[1] == "hold" {
			time.Sleep(time.Minute)
		}
		os.Exit(17)
	default:
		panic("unknown scenario")
	}
	fmt.Println(`{"done":true}`)
}
