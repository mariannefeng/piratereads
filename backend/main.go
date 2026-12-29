package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gorilla/mux"
	"github.com/joho/godotenv"
	_ "github.com/mariannefeng/piratereads/backend/docs"
	posthog "github.com/posthog/posthog-go"
	httpSwagger "github.com/swaggo/http-swagger"
)

const (
	goodreadsBaseURL   = "https://www.goodreads.com"
	maxPerPage         = 30
	defaultMaxPerPage  = 10
	reviewFetchTimeout = 10 * time.Second
)

var goodreadsClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var coverSizeRe = regexp.MustCompile(`\._S[XY]\d+_\.`)

var reviewFetches = make(chan struct{}, 4)

var reviewDateCache = struct {
	sync.RWMutex
	dates map[string]string
}{dates: map[string]string{}}

type book struct {
	BookTitle       string  `json:"book_title"`
	BookAuthor      string  `json:"book_author"`
	BookCoverSmall  string  `json:"book_cover_small"`
	BookCoverMedium string  `json:"book_cover_medium"`
	BookCoverLarge  string  `json:"book_cover_large"`
	Isbn            string  `json:"isbn"`
	BookLink        string  `json:"book_link"`
	AverageRating   float64 `json:"avg_rating"`

	Rating            *int    `json:"rating,omitempty"`
	ReviewText        *string `json:"review_text,omitempty"`
	ReviewPublishedOn *string `json:"review_published_on,omitempty"`
}

type shelfResponse struct {
	Count int     `json:"count"`
	Books []*book `json:"books"`
}

//	@title		piratereads API
//	@host		api.piratereads.com
//	@schemes	https
//	@BasePath	/

//	@Tag.name			shelf
//	@Tag.description	Fetch a user's Goodreads shelves

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{w, http.StatusOK}
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

func analyticsMiddleware(client posthog.Client) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rw := newResponseWriter(w)
			next.ServeHTTP(rw, r)

			ip := r.Header.Get("CF-Connecting-IP")
			if ip == "" {
				ip = strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0])
			}
			if ip == "" {
				host, _, err := net.SplitHostPort(r.RemoteAddr)
				if err == nil {
					ip = host
				}
			}

			distinctID := fmt.Sprintf("%x", sha256.Sum256([]byte(ip)))

			props := posthog.NewProperties().
				Set("$ip", ip).
				Set("endpoint", r.URL.Path).
				Set("method", r.Method).
				Set("status_code", rw.statusCode)

			if userID := mux.Vars(r)["user_id"]; userID != "" {
				props.Set("goodreads_user_id", userID)
			}

			if err := client.Enqueue(posthog.Capture{
				DistinctId: distinctID,
				Event:      "api_request",
				Properties: props,
			}); err != nil {
				log.Printf("posthog enqueue error: %v", err)
			}
		})
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func cleanText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func fieldValue(row *goquery.Selection, field string) *goquery.Selection {
	return row.Find("td.field." + field + " .value")
}

func coverURLs(src string) (small, medium, large string) {
	return coverSizeRe.ReplaceAllString(src, "._SY75_."),
		coverSizeRe.ReplaceAllString(src, "._SX98_."),
		coverSizeRe.ReplaceAllString(src, "._SX318_.")
}

func authorName(s string) string {
	s = cleanText(s)
	if last, first, ok := strings.Cut(s, ", "); ok {
		return first + " " + last
	}
	return s
}

func reviewText(row *goquery.Selection) string {
	cell := fieldValue(row, "review")
	text := cell.Find(`span[id^="freeTextreview"]`).First()
	if text.Length() == 0 {
		text = cell.Find(`span[id^="freeTextContainerreview"]`).First()
	}
	text.Find("br").ReplaceWithHtml("\n")
	return strings.TrimSpace(text.Text())
}

func parseBook(row *goquery.Selection, shelf string) *book {
	titleLink := row.Find("td.field.title a").First()
	title, ok := titleLink.Attr("title")
	if !ok {
		title = titleLink.Text()
	}
	href, _ := titleLink.Attr("href")
	coverSrc, _ := row.Find("td.field.cover img").First().Attr("src")
	small, medium, large := coverURLs(coverSrc)
	avgRating, _ := strconv.ParseFloat(strings.TrimSpace(fieldValue(row, "avg_rating").Text()), 64)

	b := &book{
		BookTitle:       cleanText(title),
		BookAuthor:      authorName(row.Find("td.field.author a").First().Text()),
		BookCoverSmall:  small,
		BookCoverMedium: medium,
		BookCoverLarge:  large,
		BookLink:        goodreadsBaseURL + href,
		Isbn:            strings.TrimSpace(fieldValue(row, "isbn").Text()),
		AverageRating:   avgRating,
	}

	if shelf == "read" {
		rating := row.Find("td.field.rating .readOnlyStar.full").Length()
		b.Rating = &rating
	}

	if shelf == "did-not-finish" || shelf == "read" {
		text := reviewText(row)
		b.ReviewText = &text
	}

	return b
}

func fetchReviewDate(ctx context.Context, reviewID string) (string, error) {
	select {
	case reviewFetches <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-reviewFetches }()

	ctx, cancel := context.WithTimeout(ctx, reviewFetchTimeout)
	defer cancel()

	resp, err := goodreadsGet(ctx, goodreadsBaseURL+"/review/show/"+url.PathEscape(reviewID))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d (location %q)", resp.StatusCode, resp.Header.Get("Location"))
	}

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return "", err
	}

	if v, ok := doc.Find(".dtreviewed .value-title").First().Attr("title"); ok {
		if t, err := time.Parse("2006-01-02", strings.TrimSpace(v)); err == nil {
			return t.Format("2006-01-02"), nil
		}
	}
	raw := cleanText(doc.Find(`[itemprop="datePublished"]`).First().Text())
	if t, err := time.Parse("Jan 02, 2006", raw); err == nil {
		return t.Format("2006-01-02"), nil
	}
	return "", fmt.Errorf("no published date found")
}

func addReviewDates(ctx context.Context, books []*book, reviewIDs []string) {
	var wg sync.WaitGroup
	for i, id := range reviewIDs {
		if id == "" {
			continue
		}

		reviewDateCache.RLock()
		date, ok := reviewDateCache.dates[id]
		reviewDateCache.RUnlock()
		if ok {
			books[i].ReviewPublishedOn = &date
			continue
		}

		wg.Add(1)
		go func(b *book, id string) {
			defer wg.Done()
			date, err := fetchReviewDate(ctx, id)
			if err != nil {
				log.Printf("error fetching review date for review %s, using date added: %v", id, err)
				return
			}
			reviewDateCache.Lock()
			reviewDateCache.dates[id] = date
			reviewDateCache.Unlock()
			b.ReviewPublishedOn = &date
		}(books[i], id)
	}
	wg.Wait()
}

func fetchShelfBooks(w http.ResponseWriter, r *http.Request, shelf string) {
	vars := mux.Vars(r)
	userId := vars["user_id"]
	if strings.TrimSpace(userId) == "" {
		http.NotFound(w, r)
		return
	}

	query := r.URL.Query()

	perPage := defaultMaxPerPage
	if v := query.Get("per_page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > maxPerPage {
			http.Error(w, fmt.Sprintf("per_page must be an integer between 1 and %d", maxPerPage), http.StatusBadRequest)
			return
		}
		perPage = n
	}

	page := 1
	if v := query.Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			http.Error(w, "page must be a positive integer", http.StatusBadRequest)
			return
		}
		page = n
	}

	listURL := fmt.Sprintf(
		"%s/review/list/%s?view=table&shelf=%s&per_page=%d&page=%d&sort=date_updated",
		goodreadsBaseURL,
		url.PathEscape(userId),
		shelf,
		perPage,
		page,
	)

	fail := func(format string, args ...any) {
		log.Printf("goodreads shelf %q (shelf=%s): "+format, append([]any{userId, shelf}, args...)...)
		http.Error(w, "failed to fetch books", http.StatusInternalServerError)
	}

	resp, err := goodreadsGet(r.Context(), listURL)
	if err != nil {
		fail("fetching: %v", err)
		return
	}
	defer resp.Body.Close()

	if isWAFChallenge(resp) {
		fail("still challenged by AWS WAF after refreshing the token (status %d)", resp.StatusCode)
		return
	}
	if loc := resp.Header.Get("Location"); strings.Contains(loc, "/user/sign_in") {
		fail("redirected to sign in, GOODREADS_COOKIE session has expired")
		return
	}
	if resp.StatusCode != http.StatusOK {
		fail("status %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
		return
	}

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		fail("parsing: %v", err)
		return
	}

	if doc.Find("table#books").Length() == 0 {
		fail("no books table on page")
		return
	}

	rows := doc.Find("table#books tr.bookalike.review")
	books := make([]*book, 0, rows.Length())
	reviewIDs := make([]string, 0, rows.Length())
	rows.Each(func(_ int, row *goquery.Selection) {
		books = append(books, parseBook(row, shelf))
		id, _ := row.Attr("id")
		reviewIDs = append(reviewIDs, strings.TrimPrefix(id, "review_"))
	})

	if shelf == "read" || shelf == "did-not-finish" {
		addReviewDates(r.Context(), books, reviewIDs)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(shelfResponse{Count: len(books), Books: books}); err != nil {
		log.Printf("error encoding shelf response: %v", err)
	}
}

// getReadHandler godoc
//
//	@ID				get-read
//	@Summary		Read list of books
//	@Description	Returns a paginated list of read books, will include rating and review text if available.
//	@Tags			shelf
//	@Param			user_id		path	string	true	"goodreads user id"
//	@Param			per_page	query	int		false	"number of books per page (1-30, default 10)"
//	@Param			page		query	int		false	"page number"
//	@Produce		json
//	@Success		200	{object}	shelfResponse
//	@Failure		400	{string}	string	"invalid request"
//	@Failure		500	{string}	string	"failed to fetch books"
//	@Router			/{user_id}/read [get]
func getReadHandler(w http.ResponseWriter, r *http.Request) {
	fetchShelfBooks(w, r, "read")
}

// getDNFHandler godoc
//
//	@ID				get-dnf
//	@Summary		DNF list of books
//	@Description	Returns a paginated list of books the user did not finish, will include review text if available
//	@Tags			shelf
//	@Param			user_id		path	string	true	"goodreads user id"
//	@Param			per_page	query	int		false	"number of books per page (1-30, default 10)"
//	@Param			page		query	int		false	"page number"
//	@Produce		json
//	@Success		200	{object}	shelfResponse
//	@Failure		400	{string}	string	"invalid request"
//	@Failure		500	{string}	string	"failed to fetch books"
//	@Router			/{user_id}/dnf [get]
func getDNFHandler(w http.ResponseWriter, r *http.Request) {
	fetchShelfBooks(w, r, "did-not-finish")
}

// getCurrentlyReadingHandler godoc
//
//	@ID				get-currently-reading
//	@Summary		Currently reading
//	@Description	Returns a paginated list of books the user is currently reading
//	@Tags			shelf
//	@Param			user_id		path	string	true	"goodreads user id"
//	@Param			per_page	query	int		false	"number of books per page (1-30, default 10)"
//	@Param			page		query	int		false	"page number"
//	@Produce		json
//	@Success		200	{object}	shelfResponse
//	@Failure		400	{string}	string	"invalid request"
//	@Failure		500	{string}	string	"failed to fetch books"
//	@Router			/{user_id}/currently-reading [get]
func getCurrentlyReadingHandler(w http.ResponseWriter, r *http.Request) {
	fetchShelfBooks(w, r, "currently-reading")
}

// getWantToReadHandler godoc
//
//	@ID				get-want-to-read
//	@Summary		Want to read list of books
//	@Description	Returns a paginated list of books the user wants to read
//	@Tags			shelf
//	@Param			user_id		path	string	true	"goodreads user id"
//	@Param			per_page	query	int		false	"number of books per page (1-30, default 10)"
//	@Param			page		query	int		false	"page number"
//	@Produce		json
//	@Success		200	{object}	shelfResponse
//	@Failure		400	{string}	string	"invalid request"
//	@Failure		500	{string}	string	"failed to fetch books"
//	@Router			/{user_id}/want-to-read [get]
func getWantToReadHandler(w http.ResponseWriter, r *http.Request) {
	fetchShelfBooks(w, r, "to-read")
}

func main() {
	if err := godotenv.Load(); err != nil {
		log.Printf("no .env file found: %v", err)
	}

	goodreadsCookie := os.Getenv("GOODREADS_COOKIE")
	if goodreadsCookie == "" {
		log.Printf("GOODREADS_COOKIE is not set, shelf requests will fail until it is")
	}
	session = newGoodreadsSession(goodreadsCookie)
	go session.run(context.Background())

	r := mux.NewRouter()

	r.HandleFunc("/{user_id}/read", getReadHandler).Methods(http.MethodGet)
	r.HandleFunc("/{user_id}/currently-reading", getCurrentlyReadingHandler).Methods(http.MethodGet)
	r.HandleFunc("/{user_id}/want-to-read", getWantToReadHandler).Methods(http.MethodGet)
	r.HandleFunc("/{user_id}/dnf", getDNFHandler).Methods(http.MethodGet)

	r.HandleFunc("/swagger", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/swagger/index.html", http.StatusMovedPermanently)
	})
	r.PathPrefix("/swagger/").Handler(httpSwagger.WrapHandler)

	r.Use(corsMiddleware)

	if apiKey := os.Getenv("POSTHOG_API_KEY"); apiKey != "" {

		disableGeoIP := false
		phClient, err := posthog.NewWithConfig(apiKey, posthog.Config{
			Endpoint:     "https://us.i.posthog.com",
			DisableGeoIP: &disableGeoIP,
		})
		if err != nil {
			log.Printf("posthog init error: %v", err)
		} else {
			defer phClient.Close()
			r.Use(analyticsMiddleware(phClient))
		}
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("listening on http://localhost:%s", port)
	log.Fatal(http.ListenAndServe(":"+port, r))
}
