package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"crevo-builder/internal/models"
	"crevo-builder/internal/registry"

	"github.com/sirupsen/logrus"
)

// ToolResult represents the result of executing a tool
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Success    bool   `json:"success"`
	Content    string `json:"content"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// Executor routes tool calls to appropriate handlers
type Executor struct {
	file          *FileExecutor
	build         *BuildExecutor
	integration   *IntegrationExecutor
	template      *TemplateExecutor
	designIntel   *DesignIntelligenceExecutor
	siteMemory    *SiteMemoryExecutor
	aeo           *AEOExecutor
	serverKey     string
	laravelURL    string
	fileChanges   bool
	codeChanges   bool
	fileChangesMu sync.Mutex   // Separate mutex for fileChanges/codeChanges to avoid deadlock
	mu            sync.RWMutex // Main mutex for batch execution coordination
	depsMu        sync.Mutex   // Guards depsInstalled flag
	depsInstalled bool         // Whether npm install has been run
	logger        *logrus.Logger
	toolConfig    models.ToolExecutionConfig
	themePreset   *models.ThemePreset
}

// NewExecutor creates a new executor with lazy workspace initialization
func NewExecutor(workspacePath string, logger *logrus.Logger, toolConfig models.ToolExecutionConfig) *Executor {
	defaultToolConfig := models.DefaultToolConfig()
	if toolConfig.Timeout == 0 {
		toolConfig = defaultToolConfig
	}
	fileExec := NewFileExecutor(workspacePath, toolConfig)
	fileExec.SetLogger(logger)
	return &Executor{
		file:        fileExec,
		build:       NewBuildExecutor(workspacePath, toolConfig),
		integration: NewIntegrationExecutor(workspacePath),
		designIntel: NewDesignIntelligenceExecutor(workspacePath),
		siteMemory:  NewSiteMemoryExecutor(workspacePath),
		aeo:         NewAEOExecutor(workspacePath),
		logger:      logger,
		template:    nil, // No template support
		toolConfig:  toolConfig,
	}
}

// NewExecutorWithTemplate creates a new executor with template fetching support
func NewExecutorWithTemplate(workspacePath, serverKey, laravelURL string, logger *logrus.Logger, toolConfig models.ToolExecutionConfig) *Executor {
	defaultToolConfig := models.DefaultToolConfig()
	if toolConfig.Timeout == 0 {
		toolConfig = defaultToolConfig
	}
	fileExec := NewFileExecutor(workspacePath, toolConfig)
	fileExec.SetLogger(logger)
	return &Executor{
		file:        fileExec,
		build:       NewBuildExecutor(workspacePath, toolConfig),
		integration: NewIntegrationExecutor(workspacePath),
		template:    NewTemplateExecutor(serverKey, laravelURL, logger, toolConfig),
		designIntel: NewDesignIntelligenceExecutor(workspacePath),
		siteMemory:  NewSiteMemoryExecutor(workspacePath),
		aeo:         NewAEOExecutor(workspacePath),
		serverKey:   serverKey,
		laravelURL:  laravelURL,
		logger:      logger,
		toolConfig:  toolConfig,
	}
}

// SetThemePreset stores the theme preset so it can be applied after useTemplate
func (e *Executor) SetThemePreset(preset *models.ThemePreset) {
	e.themePreset = preset
}

// HasFileChanges returns whether any files were created or edited
func (e *Executor) HasFileChanges() bool {
	e.fileChangesMu.Lock()
	defer e.fileChangesMu.Unlock()
	return e.fileChanges
}

// HasCodeChanges returns true ONLY if actual website source/asset files were created, edited, or deleted
// (excludes metadata-only writes like updateSiteMemory / writeDesignIntelligence / useTemplate)
func (e *Executor) HasCodeChanges() bool {
	e.fileChangesMu.Lock()
	defer e.fileChangesMu.Unlock()
	return e.codeChanges
}

// GetServerKey returns the server key for Laravel API calls
func (e *Executor) GetServerKey() string {
	return e.serverKey
}

// ResetFileChanges resets the file change tracking
func (e *Executor) ResetFileChanges() {
	e.fileChangesMu.Lock()
	defer e.fileChangesMu.Unlock()
	e.fileChanges = false
	e.codeChanges = false
}

// ensureDependenciesInstalled runs npm install if package.json exists but node_modules doesn't.
// Uses sync.Mutex + bool flag instead of sync.Once because the first call may find no package.json
// (template not yet extracted), and subsequent calls after useTemplate must be able to retry.
func (e *Executor) ensureDependenciesInstalled(ctx context.Context) error {
	e.depsMu.Lock()
	defer e.depsMu.Unlock()

	if e.depsInstalled {
		return nil
	}

	workspacePath := e.file.workspacePath
	packageJsonPath := filepath.Join(workspacePath, "package.json")

	// If no package.json yet, return nil without setting flag (allow retry later)
	if _, err := os.Stat(packageJsonPath); os.IsNotExist(err) {
		return nil
	}

	// Use 40ms hardlink cache (or one-time offline-preferred install)
	if err := EnsureSharedNodeModules(ctx, workspacePath); err != nil {
		return fmt.Errorf("dependency setup failed: %w", err)
	}

	e.depsInstalled = true
	return nil
}

// Execute runs a tool by name with the given arguments, with timeout and retry logic
func (e *Executor) Execute(ctx context.Context, toolName string, args map[string]interface{}) (*ToolResult, error) {
	toolName = NormalizeToolName(toolName)
	if e.logger != nil {
		e.logger.WithFields(logrus.Fields{
			"tool":    toolName,
			"timeout": e.toolConfig.Timeout,
		}).Debug("Execute: starting tool execution")
	}

	timeout := time.Duration(e.toolConfig.Timeout) * time.Second
	startTime := time.Now()

	for attempt := 0; attempt <= e.toolConfig.MaxRetries; attempt++ {
		if e.logger != nil {
			e.logger.WithFields(logrus.Fields{
				"tool":    toolName,
				"attempt": attempt + 1,
				"max":     e.toolConfig.MaxRetries + 1,
			}).Debug("Execute: attempt starting")
		}

		// Check if context is already cancelled
		select {
		case <-ctx.Done():
			if e.logger != nil {
				e.logger.WithFields(logrus.Fields{
					"tool": toolName,
				}).Debug("Execute: context cancelled before attempt")
			}
			return nil, ctx.Err()
		default:
		}

		// Create timeout context for each attempt
		toolCtx, cancel := context.WithTimeout(ctx, timeout)

		result, err := e.executeTool(toolCtx, toolName, args)
		cancel() // Always cancel to release resources

		if e.logger != nil {
			e.logger.WithFields(logrus.Fields{
				"tool":    toolName,
				"attempt": attempt + 1,
				"success": err == nil,
			}).Debug("Execute: attempt completed")
		}

		if err == nil {
			// Track file-modifying and real code-modifying operations (only if successful, or partial writeFiles)
			didMutate := result.Success || (toolName == "writeFiles" && strings.Contains(result.Content, "File created:"))
			if didMutate && IsFileModifying(toolName) {
				isCode := IsCodeModifying(toolName, args)
				e.fileChangesMu.Lock()
				e.fileChanges = true
				if isCode {
					e.codeChanges = true
				}
				e.fileChangesMu.Unlock()
			}
			result.DurationMs = time.Since(startTime).Milliseconds()
			if e.logger != nil {
				e.logger.WithFields(logrus.Fields{
					"tool": toolName,
				}).Debug("Execute: returning success")
			}
			return result, nil
		}

		// Check if we should retry
		if attempt >= e.toolConfig.MaxRetries {
			return nil, err
		}

		// Classify error - only retry timeout/network errors
		category := models.ClassifyError(err)
		if category != models.ErrorCategoryRetryable {
			return nil, err
		}

		// Log retry
		delay := time.Duration(200*(attempt+1)) * time.Millisecond
		e.logger.WithFields(logrus.Fields{
			"tool":     toolName,
			"attempt":  attempt + 1,
			"max":      e.toolConfig.MaxRetries + 1,
			"delay_ms": delay.Milliseconds(),
			"error":    err.Error(),
		}).Debug("Tool execution failed, retrying")

		// Wait before retry
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	return nil, fmt.Errorf("tool execution failed after %d attempts", e.toolConfig.MaxRetries+1)
}

// executeTool executes a single tool without retry logic
func (e *Executor) executeTool(ctx context.Context, toolName string, args map[string]interface{}) (*ToolResult, error) {
	// Ensure dependencies are installed before file writes (fast 0ms cached check)
	if toolName == "createFile" || toolName == "writeFile" || toolName == "writeFiles" || toolName == "editFile" {
		if err := e.ensureDependenciesInstalled(ctx); err != nil {
			if e.logger != nil {
				e.logger.WithField("error", err.Error()).Warn("ensureDependenciesInstalled failed (non-blocking)")
			}
		}
	}

	switch toolName {
	case "createFile", "writeFile":
		return e.file.CreateFile(ctx, args)
	case "writeFiles":
		return e.file.WriteFiles(ctx, args)
	case "editFile":
		return e.file.EditFile(ctx, args)
	case "readFile":
		return e.file.ReadFile(ctx, args)
	case "readFiles":
		return e.file.ReadFiles(ctx, args)
	case "listFiles":
		return e.file.ListFiles(ctx, args)
	case "searchFiles":
		return e.file.SearchFiles(ctx, args)
	case "deleteFile":
		return e.file.DeleteFile(ctx, args)
	case "listComponents":
		return e.listComponents(ctx)
	case "getComponentUsage":
		return e.getComponentUsage(ctx, args)
	case "listIcons":
		return e.listIcons(ctx, args)
	case "getIconUsage":
		return e.getIconUsage(ctx, args)
	case "analyzeProject":
		return e.analyzeProject(ctx, args)
	case "diffPreview":
		return e.file.diffPreview(ctx, args)
	case "batchEditFiles":
		return e.file.batchEditFiles(ctx, args)
	case "checkExistingComponents":
		return e.file.checkExistingComponents(ctx, args)
	case "getFileInfo":
		return e.file.getFileInfo(ctx, args)
	case "createPlan":
		return e.createPlan(ctx, args)
	case "verifyBuild":
		return e.build.VerifyBuild(ctx, args)
	case "verifyIntegration":
		return e.integration.VerifyIntegration(ctx, args)
	case "fetchTemplates":
		if e.template == nil {
			return &ToolResult{Success: false, Content: "Error: template support not configured"}, nil
		}
		return e.template.FetchTemplates(ctx)
	case "getTemplateInfo":
		if e.template == nil {
			return &ToolResult{Success: false, Content: "Error: template support not configured"}, nil
		}
		templateID, _ := args["template"].(string)
		return e.template.GetTemplateInfo(ctx, templateID)
	case "writeDesignIntelligence":
		return e.designIntel.WriteDesignIntelligence(ctx, args)
	case "readDesignIntelligence":
		return e.designIntel.ReadDesignIntelligence(ctx, args)
	case "updateSiteMemory":
		return e.siteMemory.UpdateSiteMemory(ctx, args)
	case "readSiteMemory":
		return e.siteMemory.ReadSiteMemory(ctx, args)
	case "generateAEO":
		return e.aeo.GenerateAEO(ctx, args)
	case "listImages":
		return e.listImages(ctx, args)
	case "getImageUsage":
		return e.getImageUsage(ctx, args)
	case "useTemplate":
		if e.template == nil {
			return nil, fmt.Errorf("template support not configured")
		}
		if WorkspaceHasCustomizedApp(e.file.workspacePath) {
			return &ToolResult{
				Success: false,
				Content: "Workspace already contains an existing customized website. NEVER call useTemplate on an existing website — use readFile and editFile to make targeted changes instead.",
			}, nil
		}
		templateID, _ := args["template"].(string)
		err := e.template.UseTemplate(ctx, e.file.workspacePath, templateID)
		if err == nil {
			// Template extracted — install dependencies so TypeScript validation works on first file write
			if depsErr := e.ensureDependenciesInstalled(ctx); depsErr != nil && e.logger != nil {
				e.logger.WithField("error", depsErr.Error()).Warn("ensureDependenciesInstalled after useTemplate failed (non-blocking)")
			}
			// Apply theme preset to newly extracted template CSS
			if e.themePreset != nil && e.themePreset.Light != nil && e.themePreset.Dark != nil {
				cssPath := filepath.Join(e.file.workspacePath, "src", "index.css")
				if content, readErr := os.ReadFile(cssPath); readErr == nil {
					newContent := applyThemeToCSSContent(string(content), e.themePreset.Light, e.themePreset.Dark)
					if writeErr := os.WriteFile(cssPath, []byte(newContent), 0644); writeErr != nil && e.logger != nil {
						e.logger.WithField("error", writeErr.Error()).Warn("Failed to apply theme preset to CSS")
					}
				}
			}
			return &ToolResult{Success: true, Content: fmt.Sprintf("Template '%s' applied successfully", templateID)}, nil
		}
		return nil, err
	default:
		return nil, fmt.Errorf("unknown tool: %s", toolName)
	}
}

// listComponents returns all available shadcn/ui components
func (e *Executor) listComponents(ctx context.Context) (*ToolResult, error) {
	result := registry.GetAllComponents()
	return &ToolResult{
		Success: true,
		Content: result,
	}, nil
}

// getComponentUsage returns detailed usage info for a component
func (e *Executor) getComponentUsage(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	componentName, ok := args["component"].(string)
	if !ok || componentName == "" {
		return &ToolResult{
			Success: false,
			Content: "Error: component name is required",
		}, nil
	}

	result := registry.GetComponentUsage(componentName)
	return &ToolResult{
		Success: true,
		Content: result,
	}, nil
}

// listIcons lists available Lucide React icons by category or search
func (e *Executor) listIcons(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	category, _ := args["category"].(string)
	search, _ := args["search"].(string)

	var result string
	if search != "" {
		result = registry.SearchIcons(search)
	} else if category != "" {
		result = registry.GetIconsByCategory(category)
	} else {
		result = registry.GetAllIconCategories()
	}

	return &ToolResult{
		Success: true,
		Content: result,
	}, nil
}

// getIconUsage returns detailed usage info for a Lucide React icon
func (e *Executor) getIconUsage(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	iconName, ok := args["icon"].(string)
	if !ok || iconName == "" {
		return &ToolResult{
			Success: false,
			Content: "Error: icon name is required",
		}, nil
	}

	result := registry.GetIconUsage(iconName)
	return &ToolResult{
		Success: true,
		Content: result,
	}, nil
}

// GetWorkspacePath returns the workspace path
func (e *Executor) GetWorkspacePath() string {
	return e.file.workspacePath
}

// analyzeProject analyzes the existing project structure
func (e *Executor) analyzeProject(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	return e.file.analyzeProject(ctx, args)
}

// ExecuteBatch executes multiple tool calls with parallel execution for read-only tools
// and sequential execution for write tools to prevent race conditions.
// Results are returned in the original order of the requests.
func (e *Executor) ExecuteBatch(ctx context.Context, requests []ToolCallRequest) []ToolResult {
	if e.logger != nil {
		e.logger.WithFields(logrus.Fields{
			"total_requests": len(requests),
		}).Debug("ExecuteBatch: starting")
	}

	if len(requests) == 0 {
		if e.logger != nil {
			e.logger.Debug("ExecuteBatch: no requests, returning nil")
		}
		return nil
	}

	// Single request: just execute it directly
	if len(requests) == 1 {
		result, err := e.Execute(ctx, requests[0].Name, requests[0].Arguments)
		if err != nil {
			return []ToolResult{{
				ToolCallID: requests[0].ID,
				Success:    false,
				Content:    fmt.Sprintf("Error: %s", err.Error()),
			}}
		}
		result.ToolCallID = requests[0].ID
		return []ToolResult{*result}
	}

	// Separate requests into read-only (parallelizable) and write (sequential)
	type indexedRequest struct {
		index int
		req   ToolCallRequest
	}

	var readOnlyReqs []indexedRequest
	var writeReqs []indexedRequest

	for i, req := range requests {
		if IsReadOnly(req.Name) {
			readOnlyReqs = append(readOnlyReqs, indexedRequest{index: i, req: req})
		} else {
			writeReqs = append(writeReqs, indexedRequest{index: i, req: req})
		}
	}

	// Results array to maintain original order
	results := make([]ToolResult, len(requests))

	// Execute read-only tools in parallel
	if len(readOnlyReqs) > 0 {
		var wg sync.WaitGroup
		var resultsMu sync.Mutex

		// Use RLock for read-only operations
		e.mu.RLock()
		for _, ir := range readOnlyReqs {
			wg.Add(1)
			go func(ir indexedRequest) {
				defer wg.Done()
				roStart := time.Now()

				result, err := e.executeReadOnly(ctx, ir.req.Name, ir.req.Arguments)
				if err != nil {
					result = &ToolResult{
						ToolCallID: ir.req.ID,
						Success:    false,
						Content:    fmt.Sprintf("Error: %s", err.Error()),
						DurationMs: time.Since(roStart).Milliseconds(),
					}
				} else {
					result.ToolCallID = ir.req.ID
					result.DurationMs = time.Since(roStart).Milliseconds()
				}

				resultsMu.Lock()
				results[ir.index] = *result
				resultsMu.Unlock()
			}(ir)
		}
		wg.Wait()
		e.mu.RUnlock()
	}

	// Execute write tools:
	// Parallelize contiguous runs of independent createFile/editFile calls targeting distinct normalized paths.
	// Keep sequential locking for same-path writes, writeFiles, deleteFile, verifyBuild, useTemplate, and other state tools.
	if e.logger != nil {
		e.logger.WithFields(logrus.Fields{
			"write_tools_count": len(writeReqs),
		}).Debug("ExecuteBatch: starting write tools execution")
	}

	pathCounts := make(map[string]int, len(writeReqs))
	for _, ir := range writeReqs {
		if norm := normalizeBatchWritePath(ir.req); norm != "" {
			pathCounts[norm]++
		}
	}

	for i := 0; i < len(writeReqs); {
		select {
		case <-ctx.Done():
			if e.logger != nil {
				e.logger.WithFields(logrus.Fields{
					"tool": writeReqs[i].req.Name,
				}).Debug("ExecuteBatch: context cancelled before write execution")
			}
			return nil
		default:
		}

		// Collect contiguous parallelizable file writes targeting unique normalized paths
		if isParallelizableSingleFileWrite(writeReqs[i].req) && pathCounts[normalizeBatchWritePath(writeReqs[i].req)] == 1 {
			groupStart := i
			for i < len(writeReqs) &&
				isParallelizableSingleFileWrite(writeReqs[i].req) &&
				pathCounts[normalizeBatchWritePath(writeReqs[i].req)] == 1 {
				i++
			}
			group := writeReqs[groupStart:i]

			if len(group) > 1 {
				e.mu.Lock()
				var wg sync.WaitGroup
				var resultsMu sync.Mutex
				for _, ir := range group {
					wg.Add(1)
					go func(ir indexedRequest) {
						defer wg.Done()
						result, err := e.Execute(ctx, ir.req.Name, ir.req.Arguments)
						var tr ToolResult
						if err != nil {
							tr = ToolResult{
								ToolCallID: ir.req.ID,
								Success:    false,
								Content:    fmt.Sprintf("Error: %s", err.Error()),
							}
						} else {
							result.ToolCallID = ir.req.ID
							tr = *result
						}
						resultsMu.Lock()
						results[ir.index] = tr
						resultsMu.Unlock()
					}(ir)
				}
				wg.Wait()
				e.mu.Unlock()
				continue
			}

			// Single item group: run directly under exclusive lock
			ir := group[0]
			e.mu.Lock()
			result, err := e.Execute(ctx, ir.req.Name, ir.req.Arguments)
			e.mu.Unlock()
			if err != nil {
				results[ir.index] = ToolResult{
					ToolCallID: ir.req.ID,
					Success:    false,
					Content:    fmt.Sprintf("Error: %s", err.Error()),
				}
			} else {
				result.ToolCallID = ir.req.ID
				results[ir.index] = *result
			}
			continue
		}

		// Sequential execution for same-path writes, writeFiles, deleteFile, verifyBuild, useTemplate, etc.
		ir := writeReqs[i]
		i++

		e.mu.Lock()
		if e.logger != nil {
			e.logger.WithFields(logrus.Fields{
				"tool":  ir.req.Name,
				"index": i - 1,
			}).Debug("ExecuteBatch: lock acquired, calling Execute")
		}

		result, err := e.Execute(ctx, ir.req.Name, ir.req.Arguments)
		e.mu.Unlock()

		if err != nil {
			results[ir.index] = ToolResult{
				ToolCallID: ir.req.ID,
				Success:    false,
				Content:    fmt.Sprintf("Error: %s", err.Error()),
			}
		} else {
			result.ToolCallID = ir.req.ID
			results[ir.index] = *result
		}
	}

	if e.logger != nil {
		e.logger.WithFields(logrus.Fields{
			"total_results": len(results),
		}).Debug("ExecuteBatch: completed, returning results")
	}
	return results
}

// isParallelizableSingleFileWrite returns true for single-file createFile/editFile operations
// that can safely run concurrently when targeting distinct normalized paths.
func isParallelizableSingleFileWrite(req ToolCallRequest) bool {
	switch req.Name {
	case "createFile", "writeFile", "editFile":
		return normalizeBatchWritePath(req) != ""
	default:
		return false
	}
}

// normalizeBatchWritePath extracts and normalizes the target file path for a write tool request.
func normalizeBatchWritePath(req ToolCallRequest) string {
	path, ok := req.Arguments["path"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return ""
	}
	cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
	return strings.TrimPrefix(cleaned, "./")
}

// executeReadOnly executes a read-only tool without locking
// This should only be called while holding at least a read lock
func (e *Executor) executeReadOnly(ctx context.Context, toolName string, args map[string]interface{}) (*ToolResult, error) {
	switch toolName {
	case "readFile":
		return e.file.ReadFile(ctx, args)
	case "readFiles":
		return e.file.ReadFiles(ctx, args)
	case "listFiles":
		return e.file.ListFiles(ctx, args)
	case "searchFiles":
		return e.file.SearchFiles(ctx, args)
	case "listComponents":
		return e.listComponents(ctx)
	case "getComponentUsage":
		return e.getComponentUsage(ctx, args)
	case "listIcons":
		return e.listIcons(ctx, args)
	case "getIconUsage":
		return e.getIconUsage(ctx, args)
	case "analyzeProject":
		return e.analyzeProject(ctx, args)
	case "diffPreview":
		return e.file.diffPreview(ctx, args)
	case "checkExistingComponents":
		return e.file.checkExistingComponents(ctx, args)
	case "getFileInfo":
		return e.file.getFileInfo(ctx, args)
	case "createPlan":
		return e.createPlan(ctx, args)
	case "verifyIntegration":
		return e.integration.VerifyIntegration(ctx, args)
	case "fetchTemplates":
		if e.template == nil {
			return &ToolResult{Success: false, Content: "Error: template support not configured"}, nil
		}
		return e.template.FetchTemplates(ctx)
	case "getTemplateInfo":
		if e.template == nil {
			return &ToolResult{Success: false, Content: "Error: template support not configured"}, nil
		}
		templateID, _ := args["template"].(string)
		return e.template.GetTemplateInfo(ctx, templateID)
	case "readDesignIntelligence":
		return e.designIntel.ReadDesignIntelligence(ctx, args)
	case "readSiteMemory":
		return e.siteMemory.ReadSiteMemory(ctx, args)
	case "listImages":
		return e.listImages(ctx, args)
	case "getImageUsage":
		return e.getImageUsage(ctx, args)
	default:
		return nil, fmt.Errorf("unknown read-only tool: %s", toolName)
	}
}

// createPlan generates a structured plan for complex tasks
func (e *Executor) createPlan(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	summary, _ := args["summary"].(string)
	stepsArray, _ := args["steps"].([]interface{})

	if len(stepsArray) == 0 {
		return &ToolResult{
			Success: false,
			Content: "Error: plan must have at least one step",
		}, nil
	}

	var sb strings.Builder
	sb.WriteString("## Plan: " + summary + "\n\n")
	sb.WriteString("### Steps (" + fmt.Sprintf("%d", len(stepsArray)) + " files)\n\n")

	for i, stepInterface := range stepsArray {
		step, ok := stepInterface.(map[string]interface{})
		if !ok {
			continue
		}
		file, _ := step["file"].(string)
		action, _ := step["action"].(string)
		description, _ := step["description"].(string)
		fmt.Fprintf(&sb, "%d. **%s** `%s`\n", i+1, action, file)
		sb.WriteString("   - " + description + "\n\n")
	}

	if deps, ok := args["dependencies"].([]interface{}); ok && len(deps) > 0 {
		sb.WriteString("### Dependencies\n\n")
		for _, depInterface := range deps {
			if dep, ok := depInterface.(string); ok {
				sb.WriteString("- " + dep + "\n")
			}
		}
		sb.WriteString("\n")
	}

	if risks, ok := args["risks"].([]interface{}); ok && len(risks) > 0 {
		sb.WriteString("### Risks to Monitor\n\n")
		for _, riskInterface := range risks {
			if risk, ok := riskInterface.(string); ok {
				sb.WriteString("- " + risk + "\n")
			}
		}
	}

	return &ToolResult{Success: true, Content: sb.String()}, nil
}

// listImages searches the stock image library or queries the dynamic stock image engine
func (e *Executor) listImages(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	imageType, _ := args["type"].(string)
	category, _ := args["category"].(string)
	query, _ := args["query"].(string)
	if category == "" && query != "" {
		category = query
	}
	mood, _ := args["mood"].(string)
	tone, _ := args["tone"].(string)
	limit := 10
	if l, ok := args["limit"].(float64); ok && l > 0 {
		limit = int(l)
		if limit > 30 {
			limit = 30
		}
	}

	results := registry.SearchImages(imageType, category, mood, tone, limit)
	seen := make(map[string]bool, len(results)+limit)
	for _, r := range results {
		if r.Filename != "" {
			seen[r.Filename] = true
		}
	}

	// Supplement with Next.js /api/images/stock when local/curated matches are fewer than requested
	if len(results) < limit && category != "" && e.laravelURL != "" {
		apiURL := fmt.Sprintf("%s/api/images/stock?q=%s&type=%s&format=json&limit=%d",
			strings.TrimRight(e.laravelURL, "/"),
			url.QueryEscape(category),
			url.QueryEscape(imageType),
			limit,
		)
		req, reqErr := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
		if reqErr == nil {
			client := &http.Client{Timeout: 4 * time.Second}
			resp, doErr := client.Do(req)
			if doErr == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var apiResp struct {
						Success bool `json:"success"`
						Images  []struct {
							Filename string `json:"filename"`
							URL      string `json:"url"`
							Type     string `json:"type"`
							Subject  string `json:"subject"`
							Category string `json:"category"`
							Tone     string `json:"tone"`
							Contrast string `json:"contrast"`
							Alt      string `json:"alt"`
						} `json:"images"`
					}
					if jsonErr := json.NewDecoder(resp.Body).Decode(&apiResp); jsonErr == nil && len(apiResp.Images) > 0 {
						for _, item := range apiResp.Images {
							if len(results) >= limit {
								break
							}
							imgUrl := item.URL
							if imgUrl == "" {
								imgUrl = item.Filename
							}
							if imgUrl == "" || seen[imgUrl] {
								continue
							}
							seen[imgUrl] = true
							results = append(results, registry.ImageEntry{
								Filename: imgUrl,
								Type:     item.Type,
								Subject:  item.Subject,
								Category: item.Category,
								Tone:     item.Tone,
								Contrast: item.Contrast,
							})
						}
					}
				}
			}
		}
	}

	// Dynamic fallback if fewer than 4 distinct images: generate indexed root-relative endpoints
	if len(results) < 4 && category != "" {
		dynType := imageType
		if dynType == "" {
			dynType = "gallery"
		}
		for idx := 0; len(results) < 4 && idx < 8; idx++ {
			dynURL := fmt.Sprintf("/api/images/stock?q=%s&type=%s&index=%d",
				url.QueryEscape(category),
				dynType,
				idx,
			)
			if seen[dynURL] {
				continue
			}
			seen[dynURL] = true
			results = append(results, registry.ImageEntry{
				Filename: dynURL,
				Type:     dynType,
				Subject:  fmt.Sprintf("%s #%d", category, idx+1),
				Category: category,
				Tone:     "light",
				Contrast: "dark-text",
			})
		}
	}

	return &ToolResult{
		Success: true,
		Content: registry.FormatImageList(results, e.laravelURL),
	}, nil
}

// getImageUsage returns usage info for a specific stock image
func (e *Executor) getImageUsage(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return &ToolResult{Success: false, Content: "Error: 'filename' parameter is required."}, nil
	}

	img := registry.FindImageByFilename(filename)
	if img == nil {
		return &ToolResult{Success: false, Content: fmt.Sprintf("Image not found: %s. Use listImages to see available images.", filename)}, nil
	}

	return &ToolResult{
		Success: true,
		Content: registry.FormatImageUsage(*img, e.laravelURL),
	}, nil
}

// applyThemeToCSSContent replaces :root and .dark CSS variable blocks with theme preset values
func applyThemeToCSSContent(css string, light, dark map[string]string) string {
	lightBlock := generateThemeCSSBlock(light)
	darkBlock := generateThemeCSSBlock(dark)

	rootPattern := regexp.MustCompile(`(:root\s*\{)([^}]*?)(\})`)
	css = rootPattern.ReplaceAllString(css, "${1}\n"+lightBlock+"${3}")

	darkPattern := regexp.MustCompile(`(\.dark\s*\{)([^}]*?)(\})`)
	css = darkPattern.ReplaceAllString(css, "${1}\n"+darkBlock+"${3}")

	return css
}

// generateThemeCSSBlock creates CSS variable declarations from a map
func generateThemeCSSBlock(vars map[string]string) string {
	var lines []string
	for name, value := range vars {
		lines = append(lines, fmt.Sprintf("  --%s: %s;", name, value))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// isStarterTemplateContent returns true when the given file content is the unedited starter
// template placeholder — either the legacy "Welcome to Your Website" string or the current
// "IMPORTANT FOR AI" / "HOME PAGE - Main App Entry Point" comment block that the template ships with.
func isStarterTemplateContent(content string) bool {
	return strings.Contains(content, "Welcome to Your Website") ||
		strings.Contains(content, "IMPORTANT FOR AI:") ||
		strings.Contains(content, "HOME PAGE - Main App Entry Point") ||
		strings.Contains(content, "REPLACE this entire file") ||
		strings.Contains(content, "Main App Entry Point")
}

// WorkspaceHasCustomizedApp returns true when the workspace already contains a customized
// application beyond the unedited starter template, preventing accidental wipes via useTemplate
// and catching builds that never modified the starter template.
// WorkspaceHasCustomizedApp returns true when the workspace appears to have an already-customized app
// on its root route ('/') beyond the untouched default starter template.
func WorkspaceHasCustomizedApp(workspacePath string) bool {
	pagesDir := filepath.Join(workspacePath, "src", "pages")
	homePath := filepath.Join(pagesDir, "Home.tsx")
	if data, err := os.ReadFile(homePath); err == nil {
		content := strings.TrimSpace(string(data))
		if content != "" && !isStarterTemplateContent(content) {
			return true
		}
	}

	// If Home.tsx is still the starter placeholder or missing, check whether '/' in routes.tsx
	// maps to a different customized page component rather than leaving <Home /> untouched on '/'.
	routesPath := filepath.Join(workspacePath, "src", "routes.tsx")
	if routesData, err := os.ReadFile(routesPath); err == nil {
		routesContent := string(routesData)
		hasRootHome := (strings.Contains(routesContent, "path: '/'") || strings.Contains(routesContent, `path: "/"`)) &&
			strings.Contains(routesContent, "<Home")
		if !hasRootHome && strings.TrimSpace(routesContent) != "" && !isStarterTemplateContent(routesContent) {
			return true
		}
	}

	// Custom templates that do not use src/pages/Home.tsx (e.g. App.tsx renders landing directly)
	if _, homeErr := os.Stat(homePath); os.IsNotExist(homeErr) {
		appPath := filepath.Join(workspacePath, "src", "App.tsx")
		if appData, err := os.ReadFile(appPath); err == nil {
			appContent := strings.TrimSpace(string(appData))
			if appContent != "" && !isStarterTemplateContent(appContent) {
				return true
			}
		}
	}

	return false
}
