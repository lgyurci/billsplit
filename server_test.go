package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func multipartBody(t *testing.T, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("image", "bill.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	return &body, mw.FormDataContentType()
}

func TestUploadAndPoll(t *testing.T) {
	s := newServer(config{}, http.DefaultClient, 1)
	release := make(chan struct{})
	s.process = func(_ context.Context, name string, img []byte) Result {
		<-release
		total := 10.0
		return Result{File: name, OK: true, Receipt: &Receipt{Total: &total}}
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	var png1 bytes.Buffer
	_ = png.Encode(&png1, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	body, ct := multipartBody(t, png1.Bytes())
	resp, err := http.Post(ts.URL+"/api/receipts", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	var j job
	_ = json.NewDecoder(resp.Body).Decode(&j)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || j.Status != statusProcessing || j.ID == "" {
		t.Fatalf("upload: status %d, job %+v", resp.StatusCode, j)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(ts.URL + "/api/receipts/" + j.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got job
		_ = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if got.Status == statusDone {
			if got.Result == nil || got.Result.Receipt == nil || *got.Result.Receipt.Total != 10 {
				t.Fatalf("bad result: %+v", got.Result)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never finished: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUploadRejectsNonImage(t *testing.T) {
	s := newServer(config{}, http.DefaultClient, 1)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	body, ct := multipartBody(t, []byte("hello, not an image"))
	resp, err := http.Post(ts.URL+"/api/receipts", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("want 415, got %d", resp.StatusCode)
	}
}

func TestUnknownJob(t *testing.T) {
	ts := httptest.NewServer(newServer(config{}, http.DefaultClient, 1).routes())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/receipts/nope")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestServesUI(t *testing.T) {
	ts := httptest.NewServer(newServer(config{}, http.DefaultClient, 1).routes())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(b.String(), "<title>") {
		t.Fatalf("index not served: %d", resp.StatusCode)
	}
}
