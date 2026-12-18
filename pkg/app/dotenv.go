package app

import (
	"fmt"
	"os"

	"github.com/joho/godotenv"
)

// LoadDotEnv loads a .env file into the process environment for local
// development. Existing environment variables take precedence (godotenv
// never overwrites). A missing file is not an error; a malformed file is.
//
// Only the *-local entry points call this: production binaries read
// exclusively from the real environment so a stray .env file inside a
// container can never influence a deployment.
func LoadDotEnv() {
	if _, err := os.Stat(".env"); os.IsNotExist(err) {
		return
	}
	if err := godotenv.Load(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to load .env: %v\n", err)
		os.Exit(1)
	}
}
