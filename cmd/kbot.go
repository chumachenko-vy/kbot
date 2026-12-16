package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	telebot "gopkg.in/telebot.v4"
)

var TeleToken = os.Getenv("TELE_TOKEN")

// tracer creates spans. It is safe to create it before setupTelemetry:
// the global provider delegates to the real one once it is set.
var tracer = otel.Tracer(instrumentationName)

// ctxKey is the key under which the request context (with the current span)
// is stored in telebot.Context, so handlers can continue the same trace.
const ctxKey = "otel-ctx"

// botMetrics holds the metric instruments of the bot.
type botMetrics struct {
	messages metric.Int64Counter     // kbot_messages_total in Prometheus
	duration metric.Float64Histogram // kbot_handler_duration_seconds in Prometheus
}

func newBotMetrics() (*botMetrics, error) {
	meter := otel.Meter(instrumentationName)

	messages, err := meter.Int64Counter("kbot.messages",
		metric.WithDescription("Telegram messages handled by kbot"),
		metric.WithUnit("{message}"),
	)
	if err != nil {
		return nil, err
	}

	duration, err := meter.Float64Histogram("kbot.handler.duration",
		metric.WithDescription("Time to handle a Telegram message, including the reply"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5),
	)
	if err != nil {
		return nil, err
	}

	return &botMetrics{messages: messages, duration: duration}, nil
}

var kbotCmd = &cobra.Command{
	Use:     "kbot",
	Aliases: []string{"start"},
	Short:   "Start Telegram bot",
	Run: func(cmd *cobra.Command, args []string) {
		slog.SetDefault(newLogger())

		// ctx is cancelled on Ctrl+C or SIGTERM (what Kubernetes sends on pod stop).
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		shutdown, err := setupTelemetry(ctx)
		if err != nil {
			slog.Error("failed to set up telemetry", "error", err)
			os.Exit(1)
		}

		m, err := newBotMetrics()
		if err != nil {
			slog.Error("failed to create metrics", "error", err)
			os.Exit(1)
		}

		kbot, err := telebot.NewBot(telebot.Settings{
			Token:  TeleToken,
			Poller: &telebot.LongPoller{Timeout: 10 * time.Second},
		})
		if err != nil {
			slog.Error("check TELE_TOKEN env variable", "error", err)
			os.Exit(1)
		}

		// Middleware must be registered BEFORE the handlers:
		// telebot attaches the middleware chain at Handle() time.
		kbot.Use(telemetryMiddleware(m))

		kbot.Handle("/start", func(c telebot.Context) error {
			return reply(c, "Привіт! Напиши hello або /version")
		})

		kbot.Handle("/version", func(c telebot.Context) error {
			return reply(c, "kbot "+appVersion)
		})

		kbot.Handle(telebot.OnText, func(c telebot.Context) error {
			switch c.Text() {
			case "hello":
				return reply(c, fmt.Sprintf("Hello, I'm kbot %s!", appVersion))
			default:
				return reply(c, "Не знаю такої команди, спробуй hello")
			}
		})

		go func() {
			<-ctx.Done()
			slog.Info("shutting down")
			kbot.Stop()
		}()

		slog.Info("kbot started", "version", appVersion)
		kbot.Start()

		// Flush spans and metrics that are still in memory before exit.
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(flushCtx); err != nil {
			slog.Error("failed to flush telemetry", "error", err)
		}
	},
}

// telemetryMiddleware wraps every handler: it starts the root span of the trace,
// writes the "message received" log line and records the metrics.
func telemetryMiddleware(m *botMetrics) telebot.MiddlewareFunc {
	return func(next telebot.HandlerFunc) telebot.HandlerFunc {
		return func(c telebot.Context) error {
			command := commandName(c.Text())

			ctx, span := tracer.Start(context.Background(), "telegram "+command,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(attribute.String("kbot.command", command)),
			)
			defer span.End()

			user := ""
			if s := c.Sender(); s != nil {
				user = s.Username
				span.SetAttributes(attribute.Int64("telegram.user.id", s.ID))
			}

			c.Set(ctxKey, ctx)
			slog.InfoContext(ctx, "message received", "command", command, "user", user)

			start := time.Now()
			err := next(c)
			elapsed := time.Since(start).Seconds()

			status := "ok"
			if err != nil {
				status = "error"
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				slog.ErrorContext(ctx, "handler failed", "command", command, "error", err)
			}

			attrs := metric.WithAttributes(
				attribute.String("command", command),
				attribute.String("status", status),
			)
			m.messages.Add(ctx, 1, attrs)
			m.duration.Record(ctx, elapsed, attrs)

			slog.InfoContext(ctx, "message handled", "command", command,
				"status", status, "duration_ms", int64(elapsed*1000))
			return err
		}
	}
}

// reply sends a message inside a child span, so the trace shows how long
// the call to the Telegram API took.
func reply(c telebot.Context, text string) error {
	ctx, span := tracer.Start(requestContext(c), "telegram sendMessage",
		trace.WithSpanKind(trace.SpanKindClient),
	)
	defer span.End()

	if err := c.Send(text); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "sendMessage failed")
		return err
	}
	slog.InfoContext(ctx, "reply sent", "chars", len(text))
	return nil
}

// requestContext returns the context stored by telemetryMiddleware.
func requestContext(c telebot.Context) context.Context {
	if ctx, ok := c.Get(ctxKey).(context.Context); ok {
		return ctx
	}
	return context.Background()
}

// commandName maps message text to a short label with a bounded set of values.
// Free text must never become a metric label: every unique value would create
// a new time series in Prometheus (cardinality explosion).
func commandName(text string) string {
	switch {
	case text == "hello":
		return "hello"
	case strings.HasPrefix(text, "/"):
		cmd := strings.Fields(text)[0]
		cmd, _, _ = strings.Cut(cmd, "@") // "/start@my_bot" -> "/start"
		switch cmd {
		case "/start", "/version":
			return cmd
		}
		return "unknown_command"
	default:
		return "other"
	}
}

func init() {
	rootCmd.AddCommand(kbotCmd)
}
