package driver

import "testing"

func TestParseCloudBaseDSN(t *testing.T) {
	d, err := ParseDSN("tcb://:token@127.0.0.1:8080/6172-arsenal-6ghsckkw675119b3-1251114936/app.db/cbs?mode=ro&cache_dir=%2Ftmp%2Fcbs")
	if err != nil {
		t.Fatal(err)
	}
	if !d.IsCBS || d.Mode != "ro" || d.DB != "app.db" {
		t.Fatalf("unexpected common fields: %+v", d)
	}
	if d.CloudBaseEnvID != "arsenal-6ghsckkw675119b3" || d.CloudBaseBucketID != "6172-arsenal-6ghsckkw675119b3-1251114936" || d.KeyPrefix != "cbs" {
		t.Fatalf("unexpected CloudBase fields: %+v", d)
	}
	if d.CloudBaseAccessToken != "token" || d.CloudBaseEndpoint != "https://127.0.0.1:8080" || d.CacheDir != "/tmp/cbs" {
		t.Fatalf("unexpected auth/cache fields: %+v", d)
	}
}

func TestParseCloudBaseBucketAuthority(t *testing.T) {
	if got := bucketEnvID("6172-arsenal-6ghsckkw675119b3-1251114936"); got != "arsenal-6ghsckkw675119b3" {
		t.Fatalf("bucketEnvID=%q", got)
	}
	d, err := ParseDSN("tcb://:token@6172-arsenal-6ghsckkw675119b3-1251114936/app.db/objects")
	if err != nil {
		t.Fatal(err)
	}
	if d.CloudBaseEnvID != "arsenal-6ghsckkw675119b3" || d.CloudBaseBucketID != "6172-arsenal-6ghsckkw675119b3-1251114936" || d.CloudBaseEndpoint != "https://arsenal-6ghsckkw675119b3.api.tcloudbasegateway.com" {
		t.Fatalf("unexpected bucket-derived fields: %+v", d)
	}
}

func TestParseCloudBaseDSNRequiresToken(t *testing.T) {
	if _, err := ParseDSN("tcb://gateway.example.com/bucket/app.db"); err == nil {
		t.Fatal("CloudBase DSN without access_token was accepted")
	}
}

func TestParseCloudBaseURIEndpoint(t *testing.T) {
	d, err := ParseDSN("tcb://:token@gateway.example.com/cbs/app.db/objects")
	if err != nil {
		t.Fatal(err)
	}
	if d.CloudBaseEnvID != "" || d.CloudBaseEndpoint != "https://gateway.example.com" || d.CloudBaseBucketID != "cbs" || d.KeyPrefix != "objects" {
		t.Fatalf("unexpected URI endpoint fields: %+v", d)
	}
}

func TestParseCloudBaseURIAuthModes(t *testing.T) {
	creds, err := ParseDSN("tcb://sid:sk@gateway.example.com/cbs/app.db")
	if err != nil || creds.CloudBaseSecretID != "sid" || creds.CloudBaseSecretKey != "sk" {
		t.Fatalf("secret auth parse failed: d=%+v err=%v", creds, err)
	}
	token, err := ParseDSN("tcb://:jwt@gateway.example.com/cbs/app.db")
	if err != nil || token.CloudBaseAccessToken != "jwt" || token.CloudBaseSecretID != "" {
		t.Fatalf("token auth parse failed: d=%+v err=%v", token, err)
	}
}

func TestCloudBaseLegacySchemeIsRejected(t *testing.T) {
	if _, err := ParseDSN("cloudbase://env123/bucket?db=app.db&access_token=token"); err == nil {
		t.Fatal("legacy cloudbase:// scheme was accepted")
	}
}

func TestParseGCSAndAzureDSN(t *testing.T) {
	g, err := ParseDSN("gcs://bucket/objects?db=app.db&access_token=t")
	if err != nil || g.GCSBucket != "bucket" || g.KeyPrefix != "objects" || g.GCSAccessToken != "t" {
		t.Fatalf("unexpected GCS DSN: d=%+v err=%v", g, err)
	}
	a, err := ParseDSN("azure://account/container/objects?db=app.db&account_key=k")
	if err != nil || a.AzureAccountName != "account" || a.AzureContainer != "container" || a.KeyPrefix != "objects" || a.AzureAccountKey != "k" {
		t.Fatalf("unexpected Azure DSN: d=%+v err=%v", a, err)
	}
}
