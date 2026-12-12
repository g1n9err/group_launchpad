// cmd/worker — background job process powered by River (PostgreSQL-backed
// queue). Runs workers for the automation engine: unified group launches,
// daily sync audits, and announcement scheduling.
package main

import (
	"context"
	"fmt"
	"log/slog"
	stdmail "net/mail"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"launchpad/internal/config"
	"launchpad/internal/core/audit"
	"launchpad/internal/core/groups"
	"launchpad/internal/core/integrations"
	"launchpad/internal/dbmigrate"
	"launchpad/internal/integrations/google"
	mailgw "launchpad/internal/integrations/mail"
	slackgw "launchpad/internal/integrations/slack"
	"launchpad/internal/jobs"
	"launchpad/internal/secrets"
	"launchpad/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := newLogger(cfg.LogLevel)

	pool, err := connectWithRetry(cfg.DatabaseURL, logger)
	if err != nil {
		return err
	}
	defer pool.Close()

	if cfg.MigrateOnBoot {
		if err := dbmigrate.Up(cfg.DatabaseURL); err != nil {
			return fmt.Errorf("migrate on boot: %w", err)
		}
		logger.Info("migrations up to date")
	}

	// ── Build services first ──────────────────────────────────────────
	repo := store.New(pool)
	groupsSvc := groups.New(repo)
	// Staff emails for Drive/Classroom access (comma-separated env var).
	staffEmails := splitCSV(os.Getenv("STAFF_EMAILS"))

	// Slack
	slack := integrations.NewSlackChannelsService(nil, repo, repo, false)
	if cfg.SlackConfigured() {
		slackGateway := slackgw.NewGateway(cfg.SlackBotToken)
		slack = integrations.NewSlackChannelsService(slackGateway, repo, repo, true)
		slack.Joins = repo // successful invites reconcile onboarding joins
	}
	var slackCipher integrations.TokenCipher
	if cfg.TokenEncryptionKey != "" {
		slackCipher, err = secrets.New(cfg.TokenEncryptionKey)
		if err != nil {
			return err
		}
	}
	var fallbackSlack integrations.SlackGateway
	if cfg.SlackConfigured() {
		fallbackSlack = slackgw.NewGateway(cfg.SlackBotToken)
	}
	slackResolver := slackgw.NewWorkspaceResolver(repo, slackCipher, fallbackSlack)
	slackEnabled := cfg.SlackConfigured() || cfg.SlackOAuthConfigured()
	if slackEnabled {
		slack.SetGatewayResolver(slackResolver)
	}

	// Google (Classroom, Drive, Forms share the OAuth token source)
	auth := google.NewAuthService(cfg, repo, logger)
	classroomGateway := google.NewClassroomGateway()
	var classroomSvc *integrations.ClassroomService
	var driveSvc *integrations.DriveService
	var formsSvc *integrations.FormsService
	if auth.Configured() {
		classroomSvc = &integrations.ClassroomService{Tokens: auth, Gateway: classroomGateway, Store: repo, Operations: repo}
		driveSvc = &integrations.DriveService{Tokens: auth, Gateway: google.NewDriveGateway(), Store: repo, Operations: repo}
		formsSvc = &integrations.FormsService{Tokens: auth, GroupTokens: auth, Gateway: google.NewFormsGateway(), Store: repo, Operations: repo}
	}

	// ── Register workers ──────────────────────────────────────────────
	workers := jobs.NewLaunchWorkers(logger, slack, slackEnabled, classroomSvc, driveSvc, formsSvc, groupsSvc, staffEmails, repo, repo, repo)

	// Slack-only launch worker (legacy, still needed for older queue entries)
	river.AddWorker(workers, &jobs.SlackLaunchWorker{Store: repo, Slack: slack})

	if slackEnabled {
		var publisher jobs.AnnouncementPublisher
		if fallbackSlack != nil {
			publisher = fallbackSlack.(jobs.AnnouncementPublisher)
		}
		river.AddWorker(workers, &jobs.AnnouncementWorker{Store: repo, Slack: publisher, SlackResolver: slackgw.AnnouncementResolver{Workspaces: slackResolver}})
	}

	river.AddWorker(workers, &jobs.DailyAuditWorker{Groups: repo})

	jobConfig := jobs.Config{WorkerID: cfg.WorkerID(), SlackAnnouncementsEnabled: slackEnabled}

	var mailer interface {
		integrations.IntakeMailer
		jobs.AuditMailer
	}
	if cfg.SMTPEnabled {
		relay, err := mailgw.NewRelay(cfg.SMTPHost, cfg.SMTPPort, cfg.SMTPUsername, cfg.SMTPPassword, cfg.SMTPFrom)
		if err != nil {
			return err
		}
		mailer = relay
	}
	if cfg.GmailEnabled {
		if !auth.Configured() {
			return fmt.Errorf("GMAIL_ENABLED requires valid Google OAuth configuration")
		}
		mailer = mailgw.NewGmail(auth)
	}

	auditEmailEnabled := mailer != nil && cfg.AuditNotificationEmail != ""
	if cfg.AuditNotificationEmail != "" {
		address, err := stdmail.ParseAddress(cfg.AuditNotificationEmail)
		if err != nil || address.Address != cfg.AuditNotificationEmail || address.Name != "" {
			return fmt.Errorf("AUDIT_NOTIFICATION_EMAIL must be a single email address")
		}
	}
	if mailer != nil {
		river.AddWorker(workers, &jobs.IntakeDeliveryWorker{Store: repo, Mailer: mailer})
		river.AddWorker(workers, &jobs.ClassroomJoinDeliveryWorker{
			Store:  repo,
			Mailer: mailer,
			JoinCode: func(ctx context.Context, courseID string) (string, error) {
				token, err := auth.AccessToken(ctx)
				if err != nil {
					return "", err
				}
				return classroomGateway.JoinCode(ctx, token, courseID)
			},
		})
		jobConfig.IntakeEmailWorkers = 2
	}
	if auditEmailEnabled {
		jobConfig.AuditEmailEnabled = true
		river.AddWorker(workers, &jobs.AuditEmailWorker{Store: repo, Mailer: mailer, Recipient: cfg.AuditNotificationEmail})
	}
	resolveAuditSlack := func(ctx context.Context, groupID uuid.UUID) audit.SlackChecker {
		checker, err := slackResolver.AuditChecker(ctx, groupID)
		if err != nil {
			logger.Warn("could not resolve Slack workspace for group audit", "group_id", groupID, "error", err)
		}
		return checker
	}
	river.AddWorker(workers, &jobs.GroupAuditWorker{
		Audit: &audit.Service{
			Store: repo, ResolveSlack: resolveAuditSlack,
			ResolveGoogle: func(groupID uuid.UUID) audit.Checker { return google.NewGroupAuditChecker(auth, groupID) },
		},
		EmailEnabled: auditEmailEnabled,
	})

	client, err := jobs.NewClient(pool, workers, jobConfig)
	if err != nil {
		return err
	}
	if mailer != nil && classroomSvc != nil {
		classroomSvc.QueueJoinEmails = jobs.QueueClassroomJoinEmails(repo, client)
	}

	if _, err := client.PeriodicJobs().AddSafely(jobs.DailyAuditSchedule()); err != nil {
		return fmt.Errorf("register daily audit: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return jobs.RunWorker(ctx, client, logger)
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func connectWithRetry(url string, logger *slog.Logger) (*pgxpool.Pool, error) {
	const attempts = 30
	const delay = 1 * time.Second
	var pool *pgxpool.Pool
	var err error
	for i := 0; i < attempts; i++ {
		pool, err = pgxpool.New(context.Background(), url)
		if err == nil {
			if pingErr := pool.Ping(context.Background()); pingErr == nil {
				return pool, nil
			} else {
				err = pingErr
				pool.Close()
			}
		}
		logger.Warn("postgres not ready, retrying", "attempt", i+1, "err", err.Error())
		time.Sleep(delay)
	}
	return nil, fmt.Errorf("postgres unreachable after %d attempts: %w", attempts, err)
}
