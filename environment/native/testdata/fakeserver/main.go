// Command fakeserver behaves like a Minecraft server for the native
// environment tests on Windows: it prints its arguments and environment
// checks and the "Done" line, echoes commands, exits on "stop", crashes on
// "crash", ignores "stop" with -Dstubborn and starts a child with "spawn".
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	args := strings.Join(os.Args[1:], " ")
	if args == "child" {
		time.Sleep(time.Hour)
		return
	}
	fmt.Println("args: " + args)
	fmt.Println("home: " + os.Getenv("USERPROFILE"))
	fmt.Println("node-secret: " + os.Getenv("VAM2_NODE_SECRET"))
	fmt.Println(`Done (1.0s)! For help, type "help"`)
	stubborn := strings.Contains(args, "-Dstubborn")
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch line {
		case "stop":
			fmt.Println("Stopping the server")
			if !stubborn {
				os.Exit(0)
			}
		case "crash":
			fmt.Println("Exception in server tick loop")
			os.Exit(3)
		case "spawn":
			c := exec.Command(os.Args[0], "child")
			if err := c.Start(); err != nil {
				fmt.Println("spawn failed: " + err.Error())
			} else {
				fmt.Printf("child %d\n", c.Process.Pid)
			}
		default:
			fmt.Println("> " + line)
		}
	}
}
