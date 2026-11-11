package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"arker/internal/models"
	"arker/internal/storage"
	"arker/internal/testfixtures"
	"github.com/gin-gonic/gin"
)

func TestProfilePictureExposure(t *testing.T) {
	db := newHandlerLogTestDB(t)
	store := storage.NewMemoryStorage()
	createVideoCapture(t, db, "vid01", "https://www.tiktok.com/@someone/video/7653880597500218645", map[string]string{"yt-dlp": "completed"})
	var capture models.Capture
	if err := db.Where("short_id = ?", "vid01").First(&capture).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Capture{ShortID: "alias", ArchivedURLID: capture.ArchivedURLID, AliasOfID: &capture.ID}).Error; err != nil {
		t.Fatal(err)
	}
	profile := testfixtures.PlaceholderJPEG(t, 16, 16)
	storeTestObject(t, store, "profile.jpg", profile)
	storeTestObject(t, store, "metadata.json", []byte(`{"platform":"tiktok","post_id":"7653880597500218645","uploader":"someone"}`))
	if err := db.Model(&models.ArchiveItem{}).Where("capture_id = ?", capture.ID).Updates(map[string]any{
		"profile_picture_key": "profile.jpg", "metadata_key": "metadata.json", "storage_key": "video.mp4",
	}).Error; err != nil {
		t.Fatal(err)
	}
	router := resultRouter(db, store)
	serve := func(c *gin.Context) { ServeProfilePicture(c, store, db) }
	router.GET("/avatar/:shortid/:type", serve)
	router.HEAD("/avatar/:shortid/:type", serve)
	router.GET("/video/:shortid/manifest", func(c *gin.Context) { ServeVideoManifest(c, store, db) })

	_, body := getResult(t, router, "vid01")
	social := body["social_post"].(map[string]any)
	author := social["post"].(map[string]any)["author"].(map[string]any)
	const wantAvatarURL = "https://archive.test/avatar/vid01/yt-dlp"
	if author["profile_picture_url"] != wantAvatarURL || author["avatar_url"] != wantAvatarURL || len(social["media"].([]any)) != 1 {
		t.Fatalf("social post = %#v", social)
	}
	manifest := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://archive.test/video/vid01/manifest", nil)
	router.ServeHTTP(manifest, request)
	if manifest.Code != 200 || !bytes.Contains(manifest.Body.Bytes(), []byte(`"profile_picture_url":"https://archive.test/avatar/vid01/yt-dlp"`)) {
		t.Fatalf("manifest status %d, body %s", manifest.Code, manifest.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, "/avatar/alias/yt-dlp", nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("%s got status %d, headers %v", method, rec.Code, rec.Header())
		}
		if method == http.MethodGet && !bytes.Equal(rec.Body.Bytes(), profile) || method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatalf("%s returned unexpected body", method)
		}
	}

	for _, brand := range []string{"avif", "heic"} {
		data := testfixtures.BMFFStillHeader(brand)
		key := "profile." + brand
		storeTestObject(t, store, key, data)
		if err := db.Model(&models.ArchiveItem{}).Where("capture_id = ?", capture.ID).Update("profile_picture_key", key).Error; err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/avatar/vid01/yt-dlp", nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/"+brand || !bytes.Equal(rec.Body.Bytes(), data) {
			t.Fatalf("%s avatar status = %d, headers = %v", brand, rec.Code, rec.Header())
		}
	}

	if err := db.Model(&models.ArchiveItem{}).Where("capture_id = ?", capture.ID).Update("profile_picture_key", "").Error; err != nil {
		t.Fatal(err)
	}
	_, body = getResult(t, router, "vid01")
	author = body["social_post"].(map[string]any)["post"].(map[string]any)["author"].(map[string]any)
	if _, exists := author["profile_picture_url"]; exists {
		t.Fatalf("legacy author advertised profile_picture_url: %#v", author)
	}
	if _, exists := author["avatar_url"]; exists {
		t.Fatalf("legacy author advertised avatar_url: %#v", author)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/avatar/vid01/yt-dlp", nil))
	if rec.Code != 404 {
		t.Fatalf("legacy avatar status = %d", rec.Code)
	}
}
