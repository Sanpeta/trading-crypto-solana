//! What the analysis found out about a token, and what it means for the verdict.

use serde::Serialize;

#[derive(Debug, Clone, Copy, PartialEq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Severity {
    /// Context. Changes nothing.
    Info,
    /// Costs points.
    Warn,
    /// Rejects the token, whatever its score.
    Critical,
}

/// `code` is stored by the recorder and read by other programs: don't rename
/// one. The message is for people and can change.
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct Flag {
    pub code: &'static str,
    pub severity: Severity,
    pub message: String,
}

#[derive(Debug, Default)]
pub struct Findings {
    pub score: i32,
    pub flags: Vec<Flag>,
}

impl Findings {
    /// A check went well.
    pub fn good(&mut self, points: i32) {
        self.score += points;
    }

    /// A check found something. `cost` is subtracted from the score.
    pub fn flag(&mut self, severity: Severity, code: &'static str, cost: i32, message: impl Into<String>) {
        self.score -= cost;
        self.flags.push(Flag { code, severity, message: message.into() });
    }

    /// Filters that reject this token. Empty means it passes.
    pub fn blocked_by(&self) -> Vec<&'static str> {
        let mut codes: Vec<&'static str> = vec![];
        for f in self.flags.iter().filter(|f| f.severity == Severity::Critical) {
            if !codes.contains(&f.code) {
                codes.push(f.code);
            }
        }
        if codes.is_empty() && self.score < 0 {
            codes.push("low_score");
        }
        codes
    }

    pub fn reasons(&self) -> Vec<String> {
        self.flags.iter().map(|f| f.message.clone()).collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn one_critical_flag_rejects_whatever_the_score() {
        let mut f = Findings::default();
        f.good(100);
        f.flag(Severity::Warn, "lp_not_locked", 5, "LP");
        assert!(f.blocked_by().is_empty());
        f.flag(Severity::Critical, "top10", 50, "a");
        f.flag(Severity::Critical, "liquidity", 40, "b");
        f.flag(Severity::Critical, "top10", 0, "again");
        assert_eq!(f.blocked_by(), ["top10", "liquidity"]);
        assert_eq!(f.score, 5);
        assert_eq!(f.reasons(), ["LP", "a", "b", "again"]);
    }

    #[test]
    fn a_negative_score_rejects_only_when_nothing_else_does() {
        let mut f = Findings::default();
        f.flag(Severity::Warn, "no_supply", 30, "supply");
        assert_eq!(f.blocked_by(), ["low_score"]);
        f.flag(Severity::Critical, "liquidity", 40, "liquidity");
        assert_eq!(f.blocked_by(), ["liquidity"]);
    }

    #[test]
    fn severities_are_lowercase_in_json() {
        let flag = Flag { code: "top10", severity: Severity::Critical, message: "m".into() };
        assert_eq!(serde_json::to_string(&flag).unwrap(), r#"{"code":"top10","severity":"critical","message":"m"}"#);
    }
}
