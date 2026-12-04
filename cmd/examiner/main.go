package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the runtime image has no tzdata; needed for --timezone

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/bcrypt"

	"github.com/pavelanni/examiner/internal/handler"
	appI18n "github.com/pavelanni/examiner/internal/i18n"
	"github.com/pavelanni/examiner/internal/llm"
	"github.com/pavelanni/examiner/internal/llm/prompts"
	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/questionimport"
	"github.com/pavelanni/examiner/internal/selection"
	"github.com/pavelanni/examiner/internal/store"
	"github.com/pavelanni/examiner/internal/userutil"
)

//go:generate templ generate

func main() {
	if err := rootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

// rootCmd регистрирует команды приложения и запускает сервер по умолчанию.
func rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "examiner",
		Short: "Oral exam simulator powered by LLMs",
	}

	serve := serveCmd()
	root.AddCommand(serve, exportCmd(), prepCmd(), reactivateAdminCmd(), backupCmd(), restoreCmd(), statsCmd())

	// Make "serve" the default when no subcommand is given.
	root.RunE = serve.RunE

	// Register serve flags on root so bare `examiner --addr ...` still works.
	root.Flags().AddFlagSet(serve.Flags())

	return root
}

func serveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the HTTP exam server",
		RunE:  runServe,
	}
	f := cmd.Flags()
	f.StringP("addr", "a", ":8080", "HTTP listen address")
	f.String("db", "examiner.db", "SQLite database path")
	f.StringSliceP("questions", "q", []string{"questions/physics_en.json"}, "Paths to questions JSON files (repeatable)")
	f.String("llm-url", "http://localhost:11434/v1", "OpenAI-compatible API base URL")
	f.String("llm-key", "ollama", "API key for LLM")
	f.String("llm-model", "llama3.2", "LLM model name")
	f.Duration("llm-timeout", llm.DefaultTimeout, "Timeout per LLM attempt, including queue wait")
	f.Int("llm-max-retries", llm.DefaultMaxRetries, "LLM retries after the initial attempt (0-100)")
	f.Int("llm-max-concurrency", llm.DefaultMaxConcurrency, "Maximum simultaneous LLM requests per process")
	f.StringP("lang", "l", "en", "UI language (en, ru)")
	f.IntP("num-questions", "n", 0, "Number of questions per exam (0 = all available)")
	f.StringP("difficulty", "d", "", "Filter questions by difficulty (easy, medium, hard)")
	f.StringP("topic", "t", "", "Filter questions by topic")
	f.Int("max-followups", 3, "Maximum follow-up questions per question (enforced by the server)")
	f.Int("time-limit", 0, "Exam time limit in minutes (0 = no limit)")
	f.Bool("shuffle", true, "Randomize question order")
	f.String("base-path", "", "URL prefix for sub-path deployments (e.g. /ru)")
	f.Bool("secure-cookies", true, "Set Secure flag on session cookies")
	f.Bool("allow-registration", false, "Allow students to create their own accounts")
	f.String("score-visibility", string(model.ScoreFinal), "When students see AI scores (live, final, none)")
	f.String("prompt-variant", string(prompts.PromptStandard), "Grading prompt variant (strict, standard, lenient)")
	f.String("timezone", "Europe/Moscow", "IANA time zone for exam dates in the teacher review (e.g. Europe/Moscow, UTC)")
	f.String("admin-password", "", "Initial admin password (or set EXAMINER_ADMIN_PASSWORD)")
	f.String("log-level", "info", "Log level (debug, info, warn, error)")
	f.String("log-format", "text", "Log format (text, json)")
	f.String("backup-dir", "", "Directory for backups made from the admin page (empty disables them)")
	f.Int("backup-keep", 14, "Number of newest backups to keep (0 = keep all)")
	return cmd
}

func exportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export exam results as JSON",
		RunE:  runExport,
	}
	f := cmd.Flags()
	f.String("db", "examiner.db", "SQLite database path")
	f.String("exam-id", "", "Exam identifier (read from DB if omitted)")
	f.String("subject", "", "Subject name (read from DB if omitted)")
	f.String("date", "", "Exam date in YYYY-MM-DD format (read from DB if omitted)")
	f.String("prompt-variant", "", "Prompt variant (read from DB if omitted)")
	f.StringP("output", "o", "-", "Output file path (- for stdout)")
	f.String("log-level", "info", "Log level (debug, info, warn, error)")
	f.String("log-format", "text", "Log format (text, json)")

	return cmd
}

func prepCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "prep",
		Short: "Prepare exam database from manifest and roster",
		RunE:  runPrep,
	}
	f := cmd.Flags()
	f.StringP("manifest", "m", "", "Path to manifest YAML (required)")
	f.StringP("output-dir", "o", ".", "Directory for output files")
	f.String("log-level", "info", "Log level (debug, info, warn, error)")
	f.String("log-format", "text", "Log format (text, json)")

	_ = cmd.MarkFlagRequired("manifest")

	return cmd
}

func setupLogging(cmd *cobra.Command) {
	v := viperForCmd(cmd)

	var logLevel slog.Level
	switch strings.ToLower(v.GetString("log-level")) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}
	handlerOpts := &slog.HandlerOptions{Level: logLevel}
	var logHandler slog.Handler
	switch strings.ToLower(v.GetString("log-format")) {
	case "json":
		logHandler = slog.NewJSONHandler(os.Stderr, handlerOpts)
	default:
		logHandler = slog.NewTextHandler(os.Stderr, handlerOpts)
	}
	slog.SetDefault(slog.New(logHandler))
}

// viperForCmd binds a command's flags and environment to a fresh viper instance.
func viperForCmd(cmd *cobra.Command) *viper.Viper {
	v := viper.New()
	_ = v.BindPFlags(cmd.Flags())

	v.SetEnvPrefix("EXAMINER")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	v.SetConfigName("examiner")
	v.AddConfigPath(".")
	v.AddConfigPath("$HOME/.config/examiner")
	v.AddConfigPath("/etc/examiner")
	v.AddConfigPath("/data")
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			slog.Warn("error reading config file", "error", err)
		}
	} else {
		slog.Info("loaded config file", "path", v.ConfigFileUsed())
	}

	return v
}

// examSelection reads question_selection, the number of questions per
// difficulty (FR3-01). It replaces num-questions and difficulty; setting
// both is an error rather than silently ignoring one of them.
func examSelection(v *viper.Viper) (model.Distribution, error) {
	// Read the raw value: GetInt would turn "abc" into 0 and 1.5 into 1.
	raw := v.Get("question_selection")
	_, selectionEnv := os.LookupEnv("EXAMINER_QUESTION_SELECTION")
	if raw == nil && (slices.Contains(v.AllKeys(), "question_selection") || selectionEnv) {
		return nil, errors.New("question_selection: must map difficulties to counts; null or empty values are not allowed")
	}
	d, err := selection.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("question_selection: %w", err)
	}
	// Unchanged CLI defaults are not explicit settings. IsSet also catches
	// zero, empty and invalid legacy values that GetInt/GetString can hide.
	_, countEnv := os.LookupEnv("EXAMINER_NUM_QUESTIONS")
	_, difficultyEnv := os.LookupEnv("EXAMINER_DIFFICULTY")
	if d != nil && (v.IsSet("num-questions") || v.IsSet("difficulty") || countEnv || difficultyEnv) {
		return nil, errors.New("question_selection cannot be combined with num-questions or difficulty: remove one of them")
	}
	return d, nil
}

// logTopicAvailability logs, per topic, how many questions of
// each difficulty exams can draw from, and warns about topics too small
// for d. Students are not offered such topics.
func logTopicAvailability(db *store.Store, d model.Distribution) error {
	questions, err := db.ListQuestionsFiltered("", "")
	if err != nil {
		return err
	}
	byTopic := make(map[string][]model.Question)
	for _, q := range questions {
		byTopic[q.Topic] = append(byTopic[q.Topic], q)
	}
	if len(byTopic) == 0 {
		slog.Warn("no questions: no exam can start")
	}
	topics := make([]string, 0, len(byTopic))
	for t := range byTopic {
		topics = append(topics, t)
	}
	slices.Sort(topics)
	for _, topic := range topics {
		pools := selection.Pools(byTopic[topic])
		attrs := []any{"topic", topic}
		for _, level := range model.Difficulties {
			attrs = append(attrs, string(level), len(pools[level]))
		}
		slog.Info("questions available", attrs...)
		for _, s := range selection.Shortages(pools, d) {
			slog.Warn("not enough questions for an exam in topic", "topic", topic,
				"difficulty", string(s.Difficulty), "need", s.Need, "have", s.Have)
		}
	}
	return nil
}

// parseTimezone validates and loads the configured IANA time zone.
func parseTimezone(v *viper.Viper) (*time.Location, error) {
	tzName := strings.TrimSpace(v.GetString("timezone"))
	location, err := time.LoadLocation(tzName)
	if err != nil || tzName == "" {
		return nil, fmt.Errorf("timezone %q: not a valid IANA time zone name", tzName)
	}
	return location, nil
}

// llmOptions отклоняет некорректные значения вместо неявного преобразования в ноль.
func llmOptions(v *viper.Viper) ([]llm.Option, error) {
	timeout, err := time.ParseDuration(strings.TrimSpace(v.GetString("llm-timeout")))
	if err != nil {
		return nil, fmt.Errorf("llm-timeout: %w", err)
	}
	retries, err := strconv.Atoi(strings.TrimSpace(v.GetString("llm-max-retries")))
	if err != nil {
		return nil, fmt.Errorf("llm-max-retries: %w", err)
	}
	concurrency, err := strconv.Atoi(strings.TrimSpace(v.GetString("llm-max-concurrency")))
	if err != nil {
		return nil, fmt.Errorf("llm-max-concurrency: %w", err)
	}
	return []llm.Option{llm.WithTimeout(timeout), llm.WithMaxRetries(retries), llm.WithMaxConcurrency(concurrency)}, nil
}

// runServe validates configuration and initializes the exam HTTP service.
func runServe(cmd *cobra.Command, _ []string) error {
	setupLogging(cmd)
	v := viperForCmd(cmd)
	options, err := llmOptions(v)
	if err != nil {
		return err
	}

	// Validate the distribution before opening or changing the database.
	questionSelection, err := examSelection(v)
	if err != nil {
		return err
	}

	// Open database.
	db, err := store.New(v.GetString("db"))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()
	if questionSelection != nil {
		if err := db.ConfigureQuestionCount(questionSelection.Total()); err != nil {
			return fmt.Errorf("question_selection: %w", err)
		}
	}

	// Seed default admin user if no users exist.
	if err := seedAdmin(db, v.GetString("admin-password")); err != nil {
		return fmt.Errorf("seed admin: %w", err)
	}

	// Give owners to questions created before ownership existed (#44).
	if err := backfillQuestionOwners(db, "questions"); err != nil {
		return fmt.Errorf("backfill question owners: %w", err)
	}

	// Initialize i18n before loading questions, so validation errors are
	// reported in the instance's language.
	lang := v.GetString("lang")
	if err := appI18n.Init(lang); err != nil {
		return fmt.Errorf("init i18n: %w", err)
	}

	// Load questions from all specified files.
	loadCtx := appI18n.WithLocalizer(cmd.Context(), appI18n.NewLocalizer(lang))
	if err := loadQuestions(loadCtx, db, v.GetStringSlice("questions"), v.GetInt("max-followups"), v.GetInt("time-limit")); err != nil {
		return fmt.Errorf("load questions: %w", err)
	}

	if questionSelection != nil {
		if err := logTopicAvailability(db, questionSelection); err != nil {
			return fmt.Errorf("question availability: %w", err)
		}
	}

	scoreVisibility, err := model.ParseScoreVisibility(strings.ToLower(strings.TrimSpace(v.GetString("score-visibility"))))
	if err != nil {
		return fmt.Errorf("score-visibility: %w", err)
	}

	location, err := parseTimezone(v)
	if err != nil {
		return err
	}
	// Create LLM client.
	promptVariant := strings.ToLower(strings.TrimSpace(v.GetString("prompt-variant")))
	if !prompts.IsValidVariant(promptVariant) {
		slog.Warn("invalid prompt-variant, using standard", "variant", promptVariant)
		promptVariant = string(prompts.PromptStandard)
	}
	llmClient, err := llm.New(
		v.GetString("llm-url"),
		v.GetString("llm-key"),
		v.GetString("llm-model"),
		promptVariant,
		options...,
	)
	if err != nil {
		return fmt.Errorf("create LLM client: %w", err)
	}
	if err := llmClient.Ping(context.Background()); err != nil {
		return fmt.Errorf("LLM health check: %w", err)
	}
	slog.Info("LLM endpoint OK", "url", v.GetString("llm-url"), "model", v.GetString("llm-model"))

	// Normalize base path.
	basePath := strings.TrimRight(v.GetString("base-path"), "/")
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}

	examCfg := model.ExamConfig{
		NumQuestions:      v.GetInt("num-questions"),
		Difficulty:        v.GetString("difficulty"),
		Topic:             v.GetString("topic"),
		MaxFollowups:      v.GetInt("max-followups"),
		Shuffle:           v.GetBool("shuffle"),
		Selection:         questionSelection,
		BasePath:          basePath,
		SecureCookies:     v.GetBool("secure-cookies"),
		AllowRegistration: v.GetBool("allow-registration"),
		PromptVariant:     promptVariant,

		ScoreVisibility: scoreVisibility,
		BackupDir:       v.GetString("backup-dir"),
		BackupName:      "examiner-" + lang,
		BackupKeep:      v.GetInt("backup-keep"),
		Location:        location,
	}

	h, err := handler.New(db, llmClient, examCfg)
	if err != nil {
		return fmt.Errorf("create handler: %w", err)
	}

	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(appI18n.Middleware(lang))

	if basePath != "" {
		r.Route(basePath, func(sub chi.Router) {
			sub.Use(h.BasePathMiddleware)
			h.Routes(sub)
		})
		r.Get(basePath, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, basePath+"/", http.StatusMovedPermanently)
		})
	} else {
		r.Use(h.BasePathMiddleware)
		h.Routes(r)
	}

	// Reserve the listen address first: an accidental second start on the
	// same address must not reset grading in the server already running.
	addr := v.GetString("addr")
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	// Reclaim expired jobs and queue interrupted submissions from older versions.
	// Recover only when starting the exam server, not when opening a Store
	// from export, prep or another connection while grading is still running.
	recovered, err := db.RecoverInterruptedSessions()
	if err != nil {
		return err
	}
	if recovered > 0 {
		slog.Info("queued interrupted legacy submissions", "sessions", recovered)
	}

	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	stopWorkers := h.StartWorkers(ctx, v.GetInt("llm-max-concurrency"))
	defer stopWorkers()

	slog.Info("starting server",
		"addr", addr,
		"model", v.GetString("llm-model"),
		"llm_url", v.GetString("llm-url"),
		"lang", lang,
		"num_questions", examCfg.NumQuestions,
		"difficulty", examCfg.Difficulty,
		"topic", examCfg.Topic,
		"max_followups", examCfg.MaxFollowups,
		"score_visibility", string(examCfg.ScoreVisibility),
		"allow_registration", examCfg.AllowRegistration,
		"shuffle", examCfg.Shuffle,
		"question_selection", fmt.Sprint(map[model.Difficulty]int(examCfg.Selection)),
		"base_path", basePath,
		"timezone", location.String(),
	)
	server := &http.Server{Handler: r}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		// The dispatcher stops claiming work on cancellation. Drain accepted
		// requests before the workers and database are closed by the defers.
		drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(drainCtx); err != nil {
			_ = server.Close()
			return err
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// runExport writes an exam export whose metadata matches its saved attempts.
func runExport(cmd *cobra.Command, _ []string) error {
	setupLogging(cmd)
	v := viperForCmd(cmd)

	db, err := store.New(v.GetString("db"))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Read metadata from DB as defaults; CLI flags override.
	info, err := db.GetExamInfo()
	if err != nil {
		return fmt.Errorf("read exam metadata: %w", err)
	}

	examID := v.GetString("exam-id")
	if examID == "" {
		examID = info.ExamID
	}
	subject := v.GetString("subject")
	if subject == "" {
		subject = info.Subject
	}
	date := v.GetString("date")
	if date == "" {
		date = info.Date
	}
	promptVariant := v.GetString("prompt-variant")
	if promptVariant == "" {
		promptVariant = info.PromptVariant
	}
	if promptVariant == "" {
		promptVariant = "standard"
	}

	// Validate required fields after merging DB + flags.
	if examID == "" {
		return fmt.Errorf("exam-id is required (set via --exam-id flag or store metadata)")
	}
	if subject == "" {
		return fmt.Errorf("subject is required (set via --subject flag or store metadata)")
	}
	if date == "" {
		return fmt.Errorf("date is required (set via --date flag or store metadata)")
	}

	results, err := db.ExportAllSessions()
	if err != nil {
		return fmt.Errorf("export sessions: %w", err)
	}

	// Existing sessions are authoritative; stale prep metadata must not
	// misstate the question count imported by the grader.
	numQuestions, err := exportQuestionCount(results, info.NumQuestions)
	if err != nil {
		return err
	}

	export := model.ExamExport{
		ExamID:        examID,
		Subject:       subject,
		Date:          date,
		PromptVariant: promptVariant,
		NumQuestions:  numQuestions,
		Results:       results,
	}

	data, err := json.MarshalIndent(export, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}

	data = append(data, '\n') // trailing newline

	outPath := v.GetString("output")
	if outPath == "" || outPath == "-" {
		if _, err := os.Stdout.Write(data); err != nil {
			return fmt.Errorf("write output: %w", err)
		}
		return nil
	}

	f, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	defer func() { _ = f.Close() }() // safety net for early returns; checked below
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close output file: %w", err)
	}

	return nil
}

// loadQuestions validates and imports question files. ctx carries the
// localizer used for error messages.
func loadQuestions(ctx context.Context, db *store.Store, paths []string, maxFollowups int, timeLimit int) error {
	count, err := db.QuestionCount()
	if err != nil {
		return err
	}
	if count == 0 {
		_, err = db.CreateBlueprint(model.ExamBlueprint{
			CourseID:     1,
			Name:         "Exam",
			TimeLimit:    timeLimit,
			MaxFollowups: maxFollowups,
		})
		if err != nil {
			return err
		}
	}

	// Files loaded at startup belong to the first admin.
	adminID, err := db.FirstAdminID()
	if err != nil {
		return err
	}
	admin, err := db.GetUserByID(adminID)
	if err != nil {
		return err
	}

	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}

		// Validate every file on every start, even one already imported:
		// an invalid file stops the server with the full list of errors.
		drafts, errs := questionimport.Parse(data)
		if len(errs) > 0 {
			return fmt.Errorf("%s:\n  %s", path, strings.Join(questionimport.Localize(ctx, errs), "\n  "))
		}

		hash := sha256sum(data)
		storedHash, err := db.GetImportedFileHash(path)
		if err != nil {
			return fmt.Errorf("check import status for %s: %w", path, err)
		}

		if storedHash == hash {
			slog.Info("questions file unchanged, skipping", "path", path)
			continue
		}
		if storedHash != "" {
			slog.Warn("questions file changed since last import, skipping to avoid breaking existing sessions",
				"path", path)
			continue
		}

		var res questionimport.Result
		err = db.InQuestionTx(ctx, func(tx *store.QuestionTx) error {
			var err error
			res, err = questionimport.Apply(tx, drafts, questionimport.Options{
				Mode:      questionimport.ModeSkipExisting,
				CourseID:  1,
				File:      &questionimport.FileRecord{Name: path, Hash: hash},
				Actor:     admin,
				Published: true,
			})
			return err
		})
		if err != nil {
			return fmt.Errorf("import %s: %w", path, err)
		}
		for _, w := range questionimport.LocalizeWarnings(ctx, res.Warnings) {
			slog.Warn("question skipped", "path", path, "reason", w)
		}
		slog.Info("imported questions", "path", path, "inserted", res.Inserted, "skipped", res.Skipped)
	}

	// Report stored questions that duplicate each other. They predate the
	// duplicate checks and are not deleted: sessions may reference them;
	// all but the oldest are archived.
	groups, err := db.FindExistingDuplicates()
	if err != nil {
		slog.Warn("failed to check for duplicate questions", "error", err)
	}
	for _, g := range groups {
		ids := make([]int64, 0, len(g.Questions))
		for _, q := range g.Questions {
			ids = append(ids, q.ID)
		}
		slog.Warn("duplicate questions in database", "topic", g.Topic, "ids", ids, "text", g.Questions[0].Text)
	}

	// Always update blueprint settings to match current CLI flags.
	bp, err := db.GetBlueprint(1)
	if err == nil {
		bp.TimeLimit = timeLimit
		bp.MaxFollowups = maxFollowups
		if err := db.UpdateBlueprint(bp); err != nil {
			slog.Warn("failed to update blueprint", "error", err)
		}
	}

	return nil
}

func sha256sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func runPrep(cmd *cobra.Command, _ []string) error {
	setupLogging(cmd)
	v := viperForCmd(cmd)

	manifestPath := v.GetString("manifest")
	outputDir := filepath.Clean(v.GetString("output-dir"))

	// Parse manifest YAML.
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var manifest model.ExamManifest
	if err := yaml.Unmarshal(manifestData, &manifest); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}

	// Validate manifest fields.
	if manifest.ExamID == "" {
		return fmt.Errorf("manifest: exam_id is required")
	}
	if !filepath.IsLocal(manifest.ExamID) || manifest.ExamID == "." || strings.ContainsAny(manifest.ExamID, `/\`) {
		return fmt.Errorf("manifest: exam_id must be a file name")
	}
	if manifest.Subject == "" {
		return fmt.Errorf("manifest: subject is required")
	}
	if manifest.Date == "" {
		return fmt.Errorf("manifest: date is required")
	}
	if _, err := time.Parse("2006-01-02", manifest.Date); err != nil {
		return fmt.Errorf("manifest: date must be YYYY-MM-DD: %w", err)
	}
	if manifest.PromptVariant == "" {
		manifest.PromptVariant = string(prompts.PromptStandard)
	}
	if !prompts.IsValidVariant(manifest.PromptVariant) {
		return fmt.Errorf("manifest: invalid prompt_variant %q", manifest.PromptVariant)
	}
	if manifest.Questions == "" {
		return fmt.Errorf("manifest: questions file path is required")
	}
	if manifest.Roster == "" {
		return fmt.Errorf("manifest: roster file path is required")
	}

	// Resolve questions path relative to manifest directory.
	manifestDir := filepath.Dir(manifestPath)
	questionsPath := manifest.Questions
	if !filepath.IsAbs(questionsPath) {
		questionsPath = filepath.Join(manifestDir, questionsPath)
	}
	if _, err := os.Stat(questionsPath); err != nil {
		return fmt.Errorf("questions file: %w", err)
	}

	// Resolve roster path relative to manifest directory.
	rosterPath := manifest.Roster
	if !filepath.IsAbs(rosterPath) {
		rosterPath = filepath.Join(manifestDir, rosterPath)
	}

	dbPath := filepath.Join(outputDir, manifest.ExamID+".db")
	credsPath := filepath.Join(outputDir, manifest.ExamID+"-creds.csv")
	for _, path := range []string{dbPath, credsPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("output already exists: %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Build privately on the destination filesystem. Closing SQLite checkpoints
	// the WAL before the database is made available to the examiner.
	stage, err := os.MkdirTemp(outputDir, ".examiner-prep-")
	if err != nil {
		return fmt.Errorf("create preparation directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	stagedDB := filepath.Join(stage, "exam.db")
	stagedCreds := filepath.Join(stage, "credentials.csv")
	db, err := store.New(stagedDB)
	if err != nil {
		return fmt.Errorf("create database: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Store exam metadata.
	if err := db.SetExamInfo(model.ExamInfo{
		ExamID:        manifest.ExamID,
		Subject:       manifest.Subject,
		Date:          manifest.Date,
		PromptVariant: manifest.PromptVariant,
		NumQuestions:  manifest.NumQuestions,
	}); err != nil {
		return fmt.Errorf("store exam metadata: %w", err)
	}

	// Create admin user with random password.
	adminPassword, err := userutil.RandomPassword("admin", 8)
	if err != nil {
		return fmt.Errorf("generate admin password: %w", err)
	}
	adminHash, err := bcrypt.GenerateFromPassword([]byte(adminPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}
	_, err = db.CreateUser(model.User{
		Username:     "admin",
		DisplayName:  "Administrator",
		PasswordHash: string(adminHash),
		Role:         model.UserRoleAdmin,
		Active:       true,
	})
	if err != nil {
		return fmt.Errorf("create admin user: %w", err)
	}

	if err := backfillQuestionOwners(db, filepath.Dir(questionsPath)); err != nil {
		return fmt.Errorf("backfill question owners: %w", err)
	}

	// Load questions.
	maxFollowups := manifest.MaxFollowups
	if maxFollowups == 0 {
		maxFollowups = 3
	}
	// The manifest has no language; report question errors in English.
	if err := appI18n.Init("en"); err != nil {
		return fmt.Errorf("init i18n: %w", err)
	}
	loadCtx := appI18n.WithLocalizer(cmd.Context(), appI18n.NewLocalizer("en"))
	if err := loadQuestions(loadCtx, db, []string{questionsPath}, maxFollowups, manifest.TimeLimit); err != nil {
		return fmt.Errorf("load questions: %w", err)
	}

	// Import student users from roster CSV.
	rosterFile, err := os.Open(rosterPath)
	if err != nil {
		return fmt.Errorf("open roster: %w", err)
	}
	defer func() { _ = rosterFile.Close() }()

	prefix := strings.ToLower(manifest.Subject)
	if len(prefix) > 4 {
		prefix = prefix[:4]
	}

	studentCreds, err := userutil.ImportCSV(rosterFile, db, userutil.ImportConfig{
		Role:           model.UserRoleStudent,
		PasswordPrefix: prefix,
	})
	if err != nil {
		return fmt.Errorf("import roster: %w", err)
	}

	// Write credentials CSV (admin first, then students).
	credsFile, err := os.OpenFile(stagedCreds, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create credentials file: %w", err)
	}
	defer func() { _ = credsFile.Close() }()

	adminCred := userutil.Credential{
		DisplayName: "Administrator",
		Username:    "admin",
		Password:    adminPassword,
	}
	allCreds := append([]userutil.Credential{adminCred}, studentCreds...)
	if err := writePrepCredentials(credsFile, allCreds); err != nil {
		return fmt.Errorf("write credentials CSV: %w", err)
	}
	if err := credsFile.Close(); err != nil {
		return fmt.Errorf("close credentials file: %w", err)
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}

	// Publish without replacement so simultaneous preparations cannot mix outputs.
	// Publish the database last: a visible database has its matching credentials.
	if err := publishPrepFile(stagedCreds, credsPath); err != nil {
		return fmt.Errorf("publish credentials %s: %w", credsPath, err)
	}
	if err := publishPrepFile(stagedDB, dbPath); err != nil {
		return errors.Join(fmt.Errorf("publish database %s: %w", dbPath, err), os.Remove(credsPath))
	}

	slog.Info("exam prepared",
		"db", dbPath,
		"credentials", credsPath,
		"students", len(studentCreds),
	)
	fmt.Printf("Database:    %s\n", dbPath)
	fmt.Printf("Credentials: %s\n", credsPath)

	return nil
}

// Some Unix filesystems synthesize permissions from their mount settings.
func writePrepCredentials(file *os.File, creds []userutil.Credential) error {
	if runtime.GOOS != "windows" {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if mode := info.Mode().Perm(); mode&^0o600 != 0 {
			return fmt.Errorf("credentials file has permissions %04o: choose an output directory that supports private files (0600)", mode)
		}
	}
	return userutil.WriteCredentialsCSV(file, creds)
}

func seedAdmin(db *store.Store, password string) error {
	count, err := db.UserCount()
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	if password == "" {
		return fmt.Errorf("admin password is required: set --admin-password flag or EXAMINER_ADMIN_PASSWORD env var")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}

	_, err = db.CreateUser(model.User{
		Username:     "admin",
		DisplayName:  "Administrator",
		PasswordHash: string(hash),
		Role:         model.UserRoleAdmin,
		Active:       true,
	})
	if err != nil {
		return fmt.Errorf("create admin user: %w", err)
	}

	slog.Info("seeded default admin user", "username", "admin")
	return nil
}
