// This worker runs only fixed synthetic scenarios over the broker pipes.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 || len(os.Environ()) != 0 {
		panic("unexpected arguments or environment")
	}
	out := json.NewEncoder(os.Stdout)
	in := json.NewDecoder(os.Stdin)
	expect := func(op, data string, ok bool, want string) {
		if err := out.Encode(map[string]string{"op": op, "name": "sample", "data": data}); err != nil {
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
	private := []string{"cache", "history", "log"}
	switch os.Args[1] {
	case "prepare":
		expect("install", "", true, "")
		expect("write", "uncommitted", true, "")
		for _, op := range private {
			expect(op, "private "+op, true, "")
		}
	case "handoff", "peer":
		if os.Args[1] == "handoff" {
			expect("dependency", "", true, "synthetic dependency")
			expect("read", "", true, "uncommitted")
		} else {
			expect("dependency", "", false, "")
			expect("read", "", false, "")
		}
		for _, op := range private {
			expect(op, "", false, "")
		}
	case "resume":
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
