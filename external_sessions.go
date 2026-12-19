package main

// 「导入已有会话」(L45): the agent's own Claude Code sessions (read only) listed and read into canonical rounds.

import (
	"context"
	"errors"
	"strings"

	"vantaloom.dev/plugins/acp-claude-code/transcript"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

var sessionCatalog = adapterkit.NewSessionCatalog()

func listClaudeSessions(ctx context.Context, req *acphostv1.AcpAdapterServiceListExternalSessionsRequest) (*acphostv1.AcpAdapterServiceListExternalSessionsResponse, error) {
	projects, err := transcript.StoreDir(req.GetUserOverride())
	if err != nil {
		return nil, err
	}
	files, err := transcript.SessionFiles(projects)
	if err != nil {
		return nil, err
	}
	entries, err := sessionCatalog.Peek(ctx, files, transcript.PeekSession)
	if err != nil {
		return nil, err
	}
	return adapterkit.PageSessions(entries, "claude-code", []string{projects}, req), nil
}

func importClaudeSession(_ context.Context, req *acphostv1.AcpAdapterServiceImportExternalSessionRequest) (*acphostv1.AcpAdapterServiceImportExternalSessionResponse, error) {
	src := strings.TrimSpace(req.GetSourcePath())
	if src == "" {
		if strings.TrimSpace(req.GetSessionId()) == "" {
			return nil, errors.New("source_path or session_id is required")
		}
		projects, err := transcript.StoreDir(req.GetUserOverride())
		if err != nil {
			return nil, err
		}
		if src, err = transcript.FindSessionByID(projects, req.GetSessionId()); err != nil {
			return nil, err
		}
	}
	lastN := 0
	if req.LastNRounds != nil {
		if req.GetLastNRounds() <= 0 {
			return nil, errors.New("last_n_rounds must be a positive integer")
		}
		lastN = int(req.GetLastNRounds())
	}
	title, cwd, rounds, totalRounds, err := transcript.ImportClaudeTranscriptTail(src, lastN)
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceImportExternalSessionResponse{
		Title:       title,
		Cwd:         cwd,
		Rounds:      rounds,
		TotalRounds: totalRounds,
	}, nil
}
