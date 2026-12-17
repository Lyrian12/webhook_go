// Command token issues a bearer token for the engine's management API.
//
//	export WEBHOOK_JWT_SECRET=$(openssl rand -hex 32)   # same value as the engine
//	TOKEN=$(go run ./cmd/token -sub billing-service -ttl 24h)
//	curl -H "Authorization: Bearer $TOKEN" localhost:4000/v1/endpoints
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"Webhook-engine/internal/auth"
)

const secretEnv = "WEBHOOK_JWT_SECRET"

func main() {
	sub := flag.String("sub", "", "who the token is for (required), shown in engine logs")
	ttl := flag.Duration("ttl", time.Hour, "how long the token stays valid")
	issuer := flag.String("iss", auth.DefaultIssuer, "iss claim; must match the engine's -jwt-issuer")
	audience := flag.String("aud", auth.DefaultAudience, "aud claim; must match the engine's -jwt-audience")
	flag.Parse()

	if *sub == "" {
		fail("-sub is required")
	}
	secret := os.Getenv(secretEnv)
	if secret == "" {
		fail("$" + secretEnv + " is not set: use the same value as the engine")
	}

	token, err := auth.Issue(auth.Config{
		Secret:   []byte(secret),
		Issuer:   *issuer,
		Audience: *audience,
	}, *sub, *ttl, time.Now())
	if err != nil {
		fail(err.Error())
	}
	fmt.Println(token)
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "token:", msg)
	os.Exit(1)
}
