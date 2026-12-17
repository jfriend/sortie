import { liveMoneyFigure } from "@/lib/figures";

import type {
  ConfigResponse,
  IssueDetailResponse,
  IssueHistoryResponse,
  StateResponse,
} from "@/api/types.gen";
import type { Figure } from "@/lib/figures";

export interface CostFigure {
  usd: number | null;
  status: string;
}

export interface BudgetLine {
  used: number | null;
  limit: number | null;
  /** False only while the limit would come from a `config` that has not loaded. */
  limitKnown: boolean;
  /** The configured base, set only while a grant raises the limit. */
  base?: number;
  /** The active grants, set only while they raise the limit. */
  granted?: number;
  /** "approved by alice: reason", set only while a grant raises the limit. */
  grantPhrase?: string;
}

export interface BudgetFigures {
  sessions: BudgetLine;
  tokens: BudgetLine & { complete: boolean };
  /** The estimated cost against the money limit; `complete` is false while the figure is a lower bound. */
  money: BudgetLine & { complete: boolean };
  /** The issue's tokens as the peek shows them; null while the spend is not known. */
  uncachedTokens: number | null;
  /** Null while no rate source is available, and when the issue has no recorded run. */
  cost: CostFigure | null;
}

function totalsCost(history: IssueHistoryResponse | null): CostFigure | null {
  return history === null
    ? null
    : { usd: history.totals.estimated_cost_usd, status: history.totals.cost_status };
}

function uncachedTotal(history: IssueHistoryResponse | null): number | null {
  return history === null ? 0 : history.totals.uncached_tokens;
}

function isHistoryTokensComplete(history: IssueHistoryResponse | null): boolean {
  return history === null ? true : history.totals.tokens_complete;
}

function sessionLine(
  used: number | null,
  base: number | null,
  granted: number | null | undefined,
  effective: number | null | undefined,
  phrase: string | undefined,
  limitKnown: boolean,
): BudgetLine {
  const raised = granted != null && granted > 0 && base != null && base > 0;
  return {
    used,
    limit: raised ? (effective ?? base + granted) : base,
    limitKnown,
    base: raised ? base : undefined,
    granted: raised ? granted : undefined,
    grantPhrase: raised && phrase ? phrase : undefined,
  };
}

function moneyLine(
  cost: CostFigure | null,
  base: number | null,
  limitKnown: boolean,
): BudgetFigures["money"] {
  const line = sessionLine(cost?.usd ?? null, base, undefined, undefined, undefined, limitKnown);
  return { ...line, complete: cost?.status === "estimated" };
}

function figuresOf(detail: IssueDetailResponse, config: ConfigResponse | undefined): BudgetFigures {
  const { running, budget_exhausted: exhausted, history } = detail;
  if (detail.status === "running" && running !== null) {
    const cost = { usd: running.issue_estimated_cost_usd, status: running.issue_cost_status };
    return {
      sessions: sessionLine(
        running.used_sessions,
        running.budget_sessions,
        running.granted_sessions,
        running.effective_sessions,
        running.session_grant_text,
        true,
      ),
      tokens: {
        used: running.used_tokens,
        limit: running.budget_tokens,
        limitKnown: true,
        complete: running.used_tokens_complete,
      },
      money: moneyLine(cost, running.budget_usd, true),
      uncachedTokens: running.used_tokens,
      cost,
    };
  }
  const totals = totalsCost(history);
  if (detail.status === "budget_exhausted" && exhausted !== null) {
    return {
      sessions: sessionLine(
        exhausted.used_sessions,
        exhausted.budget_sessions,
        exhausted.granted_sessions,
        exhausted.effective_sessions,
        exhausted.session_grant_text,
        true,
      ),
      tokens: {
        // A hold by the session budget carries no token figure of its own; History's figure keeps the note honest.
        used: exhausted.budget_tokens === null ? uncachedTotal(history) : exhausted.used_tokens,
        limit: exhausted.budget_tokens,
        limitKnown: true,
        complete:
          exhausted.budget_tokens === null
            ? isHistoryTokensComplete(history)
            : exhausted.unmeasured_sessions === 0,
      },
      money: moneyLine(totals, exhausted.budget_usd, true),
      uncachedTokens: uncachedTotal(history),
      cost: totals,
    };
  }
  const isKnown = config !== undefined;
  return {
    sessions: sessionLine(
      history === null ? 0 : history.totals.run_count,
      config?.agent.max_sessions ?? null,
      detail.granted_sessions,
      detail.effective_sessions,
      detail.session_grant_text,
      isKnown,
    ),
    tokens: {
      used: uncachedTotal(history),
      limit: config?.agent.max_tokens ?? null,
      limitKnown: isKnown,
      complete: isHistoryTokensComplete(history),
    },
    money: moneyLine(totals, config?.agent.max_cost_usd ?? null, isKnown),
    uncachedTokens: uncachedTotal(history),
    cost: totals,
  };
}

/** Reports whether a rate source is available, which the state response says by carrying `cost_unpriced_running`. */
export function hasRateSource(state: StateResponse | undefined): boolean {
  return state?.cost_unpriced_running !== undefined;
}

/** A figure Sortie does not know stays null, never zero. */
export function budgetOf(
  detail: IssueDetailResponse,
  state: StateResponse | undefined,
): BudgetFigures {
  const figures = figuresOf(detail, state?.config);
  return hasRateSource(state) ? figures : { ...figures, cost: null };
}

/** The used amount, cut and noted while the cost is a lower bound; undefined when no cost meter applies. */
export function moneyBudgetFigure({ cost, money }: BudgetFigures): Figure | undefined {
  if (cost === null || money.limit === null || money.limit <= 0 || money.used === null) {
    return undefined;
  }
  return liveMoneyFigure(money.used, money.complete, "runs");
}
