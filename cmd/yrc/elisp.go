package main

import "fmt"

// elispURL is where the Emacs client can be downloaded from.
const elispURL = "https://raw.githubusercontent.com/rcy/yrc/refs/heads/main/contrib/emacs/yrc.el"

type elispCmd struct{}

func (elispCmd) Run() error {
	fmt.Println(elispURL)
	return nil
}
