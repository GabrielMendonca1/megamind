package integrations

// To add a new platform (Vercel, Netlify, ...), copy the shape of cloudflare.go:
//
//  1. Define a stateless provider type holding only an *http.Client.
//  2. Implement Provider: ID, Title, Summary(ctx, creds). Summary MUST return
//     Configured=false (nil error) when creds.Token or creds.Extra are empty,
//     otherwise fetch from the platform API and emit normalized Cards.
//  3. Register it from an init function: Register(New<Name>Provider()).
//
// Credentials come from the provider_keys collection (token + extra), entered by
// admins in the dash Integrations page and passed per request via Registry.Summaries.
// The provider id (ID()) must match the provider_keys.provider value.
//
//   Vercel  -> id "vercel",  token = API token, extra = team id
//   Netlify -> id "netlify", token = API token, extra = site id
