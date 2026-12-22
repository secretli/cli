package share_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/secretli/cli/internal/share"
	"github.com/secretli/cli/internal/share/api"
	"github.com/secretli/cli/internal/share/sharetest"
	"github.com/secretli/format/go/bundle"
	"github.com/secretli/format/go/keys"
)

// From the format's spec/vectors/envelopes.json, all under one share secret.
const (
	vectorSecret   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	vectorPassword = "correct horse battery staple"
	// oldEnvelope is of version 2, whose passwords are derived with N = 2^14.
	oldEnvelope = "v2$QuBjEhrsGr3pvv9wRhlIac_NN4EVXt54$VE557SnLoKMsmPeMqQY5RT5MvzPF19Zfm3REcqH4hIoNaG9xCWQ4_J2X9o0EYPdUgFnpzE3Dc6MW6LVaFKP4I-Bu9diGeUB9pdJ9dQw4PWNO75NB23qMuOp2jl793KocSRohka4"
	// laterEnvelope names a derivation that doesn't exist yet.
	laterEnvelope = "v3$fAFGt7D4_YOC1Laclek5sFIsE2u3B-KD$-UfKPTUduiGwMkxqTadwRIWb3Z9wRaULmkNCXC7X2Nok-sMd0-OzenYnVYrmX9kOsARolwVepX2ZEfWj5KhX5M7JL3ICqgzSoC2cjDQpC7kucgsUAqmfmqr6T9pNhKO_j67RUVBb0LwDBm57UzjrhseCLWIkjiBesLLwz0sLRr7Gdgo3G-cJfTF1fBgDTmgMXqO18BMBhIdt-LNrS1OaIB5m5t6uYhvhGT0CVNWECvDTD-Sr-7jCbCszS8EAwkLQ9qkuq7--qNwEyRCEziF02xLP7eQDBcj0Mbuh2UyTBQtHVoBtm5MozqyK-IehJIw0rI-heWCgAWNWS2mvd7UJbh1VU0ZNpLRzvfqnh7LawkmSrjcgcdoyHXVYZPI7g04LWjE_8SqfWhHNcIezp9Oc2F5CaSwqM55gGglblbc1dDLS5tdoTkeiqjVIyO-w6dngnDrRVZat_LQCrVYuWb-6MLjq2Q9INUElnwbBamazu3KRyZsmkuGImad0-XEP0aHYK3CTH4Dvg-z336D9h9BF0lBaGV4O8obG1Z4ncKd0Xqkm0B0uW2qGwvt9SifRG1EJjNmNOZE5Bz0Anu2wWrrDQCZAMcB3JvLOnRsU6FtkVh9JryiVZzSY4v68OvbNyLE7B-m8XaQxE0aFjmkFeIWZIpGX_MGuqSC_eelVq_Qv9H1CCB3OOUhNnNTrvAMrNV22"
)

// shareVector shares a file under the vectors' secret, which always has the
// same public id: only the fake, new for every test, takes it again.
func shareVector(t *testing.T, envelope string, kdf keys.PasswordKDF) (*api.Client, share.Link) {
	t.Helper()
	srv := sharetest.New(32 * 1024 * 1024)
	t.Cleanup(srv.Close)
	blobKeys, err := keys.FromShareSecret(vectorSecret, vectorPassword, kdf)
	if err != nil {
		t.Fatal(err)
	}
	const content = "from before"
	sources := []bundle.Source{{Name: "a.txt", Type: "text/plain", Size: int64(len(content)), Reader: strings.NewReader(content)}}
	plan, err := bundle.NewStreamPlan(sources)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := bundle.EncryptStream(plan, sources, blobKeys)
	if err != nil {
		t.Fatal(err)
	}
	return api.New(srv.URL), sharetest.ShareBlob(t, srv.URL, envelope, false, blobKeys, blob).Recipient()
}

// A secret made before passwords were derived at N = 2^17 still opens.
func TestAnOlderSecretWithAPasswordOpens(t *testing.T) {
	c, link := shareVector(t, oldEnvelope, keys.PasswordKDFScrypt14)
	sink := &memorySink{}
	if _, err := share.Open(context.Background(), c, link, vectorPassword, sink, nil); err != nil {
		t.Fatal(err)
	}
	if got := sink.files["a.txt"]; got == nil || got.String() != "from before" {
		t.Errorf("files = %v", sink.files)
	}
}

// One made by a later version is refused before a password is asked for or
// tried, which would count against the few the secret takes.
func TestANewerSecretIsRefusedUnopened(t *testing.T) {
	c, link := shareVector(t, laterEnvelope, keys.PasswordKDFScrypt17)
	for range 12 { // more often than the wrong passwords a secret takes
		_, err := share.Open(context.Background(), c, link, vectorPassword, &memorySink{}, nil)
		if !errors.Is(err, share.ErrNewerSecret) || !strings.Contains(err.Error(), "update") {
			t.Fatalf("err = %v", err)
		}
	}
}

// The envelope's version stands outside the encryption, so it must not differ
// between secrets with a password and without. And the envelope leads to the
// derivation the password went through.
func TestSharesDoNotTellWhichHaveAPassword(t *testing.T) {
	c, _ := newClient(t, 32*1024*1024)
	versions := map[string]bool{}
	for _, password := range []string{"", "hunter2"} {
		result, err := share.Share(context.Background(), c, share.Params{Text: []byte("x"), Password: password})
		if err != nil {
			t.Fatal(err)
		}
		base, err := keys.FromShareSecret(result.Link.Secret, "", "")
		if err != nil {
			t.Fatal(err)
		}
		enc := base.Encoded()
		stored, err := c.Metadata(context.Background(), enc.PublicID, enc.MetadataToken)
		if err != nil {
			t.Fatal(err)
		}
		version, _, _ := strings.Cut(stored.EncryptedMeta, "$")
		versions[version] = true
		meta, err := base.DecryptMeta(stored.EncryptedMeta)
		if err != nil {
			t.Fatal(err)
		}
		if password != "" && meta.PasswordKDF != keys.CurrentPasswordKDF {
			t.Errorf("the envelope says %q, the password went through %q", meta.PasswordKDF, keys.CurrentPasswordKDF)
		}
	}
	if len(versions) != 1 {
		t.Errorf("envelope versions = %v, want one for all", versions)
	}
}
