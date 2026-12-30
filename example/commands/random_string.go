package commands

import (
	"crypto/rand"
	"fmt"
	"math/big"

	gocli "github.com/Volta-Global/go-cli"
)

const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// maxLength bounds the allocation so a huge length cannot exhaust memory.
const maxLength = 4096

func randomString(n int) (string, error) {
	b := make([]byte, n)
	max := big.NewInt(int64(len(letterBytes)))
	for i := range b {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = letterBytes[idx.Int64()]
	}
	return string(b), nil
}

func RandomString(c *gocli.Cli) {
	length := c.Args.GetIntOr("length", 10)
	fmt.Println("Generate random string. Default length: 10")
	if length < 1 || length > maxLength {
		fmt.Printf("Invalid length %d: must be between 1 and %d\n", length, maxLength)
		return
	}

	s, err := randomString(length)
	if err != nil {
		fmt.Println("Failed to generate random string:", err)
		return
	}
	fmt.Println("Length:", length)
	fmt.Println("String:", s)
}
