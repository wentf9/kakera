/-!
# PathAlgConflict: Conflict Name Algebra & PartSuffix Windows Closure

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/pathalg/{sanitize.go,component.go,errors.go}`.
Anchored Go regression tests:
- `core/domain/pathalg/pathalg_test.go` (`TestResolveConflictNameWithMaxBytesFor_NoSelfCollisionAndInjectivity`, `TestValidatePartSuffixFor`)
- `core/domain/pathalg/fuzz_test.go` (`FuzzValidateAndSanitizePOSIX`, `FuzzValidateAndSanitizeWindows`)
-/

namespace PathAlgConflict

abbrev Name := List Char
def maxComponentBytes : Nat := 255

/-! ## 1. UTF-8/UTF-16 & Independent Component Validity Predicates -/

def utf8ByteLen (c : Char) : Nat :=
  if c.toNat < 0x80 then 1 else if c.toNat < 0x800 then 2 else if c.toNat < 0x10000 then 3 else 4
def utf16CodeUnits (c : Char) : Nat := if c.toNat < 0x10000 then 1 else 2
def byteLen : Name → Nat | [] => 0 | c :: cs => utf8ByteLen c + byteLen cs

theorem utf16_le_utf8_universal (c : Char) : utf16CodeUnits c ≤ utf8ByteLen c := by
  unfold utf16CodeUnits utf8ByteLen
  by_cases h1 : c.toNat < 0x80 <;> by_cases h2 : c.toNat < 0x800 <;> by_cases h3 : c.toNat < 0x10000 <;> simp [h1, h2, h3] <;> omega

private theorem byteLen_append (a b : Name) : byteLen (a ++ b) = byteLen a + byteLen b := by
  induction a with | nil => simp [byteLen] | cons _ _ ih => simp [byteLen, ih, Nat.add_assoc]

def isWinControlByte (c : Char) : Bool := c.toNat < 0x20
def isWinForbidden (c : Char) : Bool :=
  c == '\\' || c == '<' || c == '>' || c == ':' || c == '"' || c == '|' || c == '?' || c == '*'
def toASCIIUpper (c : Char) : Char :=
  if 97 ≤ c.toNat && c.toNat ≤ 122 then Char.ofNat (c.toNat - 32) else c
def trimRight (p : Char → Bool) (s : Name) : Name := (s.reverse.dropWhile p).reverse
def isEmptyOrTraversal (s : Name) : Bool := s == [] || s == ['.'] || s == ['.', '.']

def isWinReservedName (s : Name) : Bool :=
  let folded := (trimRight (· == ' ') (s.takeWhile (· != '.'))).map toASCIIUpper
  if folded == "CON".toList || folded == "PRN".toList || folded == "AUX".toList ||
     folded == "NUL".toList || folded == "CONIN$".toList || folded == "CONOUT$".toList then true
  else match folded with
    | [c1, c2, c3, d] => ([c1, c2, c3] == "COM".toList || [c1, c2, c3] == "LPT".toList) &&
        ((49 ≤ d.toNat && d.toNat ≤ 57) || d.toNat == 0x00B9 || d.toNat == 0x00B2 || d.toNat == 0x00B3)
    | _ => false

def ValidPOSIX (limit : Nat) (s : Name) : Prop :=
  s ≠ [] ∧ s ≠ ['.'] ∧ s ≠ ['.', '.'] ∧ (∀ c ∈ s, c ≠ '/' ∧ c.toNat ≠ 0) ∧ byteLen s ≤ limit
def ValidWindows (limit : Nat) (s : Name) : Prop :=
  ValidPOSIX limit s ∧ (∀ c ∈ s, isWinControlByte c = false ∧ isWinForbidden c = false) ∧
  (∀ c, s.getLast? = some c → c ≠ '.' ∧ c ≠ ' ') ∧ isWinReservedName s = false
def validWindowsBool (limit : Nat) (s : Name) : Bool :=
  !isEmptyOrTraversal s && s.all (fun c => c != '/' && c.toNat != 0 && !isWinControlByte c && !isWinForbidden c) &&
  byteLen s ≤ limit && (match s.getLast? with | none => false | some c => c != '.' && c != ' ') && !isWinReservedName s

/-! ## 2. Conflict Tags, Truncation & Pre/Post-Fix Models (`sanitize.go`, `component.go`) -/

def digitChar : Nat → Char
  | 0 => '0' | 1 => '1' | 2 => '2' | 3 => '3' | 4 => '4' | 5 => '5' | 6 => '6' | 7 => '7' | 8 => '8' | _ => '9'
def natDigitsAux : Nat → Nat → Name → Name
  | 0, _, acc => acc
  | fuel + 1, n, acc => if n / 10 = 0 then digitChar (n % 10) :: acc else natDigitsAux fuel (n / 10) (digitChar (n % 10) :: acc)
def natDigits (n : Nat) : Name := natDigitsAux (n + 1) n []
def conflictTag (attempt : Nat) : Name := [' ', '('] ++ natDigits attempt ++ [')']
def truncateUTF8 : Name → Nat → Name
  | [], _ => []
  | c :: cs, b => if utf8ByteLen c ≤ b then c :: truncateUTF8 cs (b - utf8ByteLen c) else []

def lastDotIdx (s : Name) : Option Nat :=
  let rec go (idx : Nat) (best : Option Nat) : Name → Option Nat
    | [] => best | c :: cs => go (idx + 1) (if c == '.' then some idx else best) cs
  go 0 none s

def splitConflictStemExt (guardRParen : Bool) (base : Name) : Name × Name :=
  match lastDotIdx base with
  | some dot => if 0 < dot && dot < base.length - 1 && (!guardRParen || base.getLast? != some ')') then (base.take dot, base.drop dot) else (base, [])
  | none => (base, [])

def buildConflictCandidateOld (base tag : Name) (limit : Nat) : Name :=
  let (stem, ext) := splitConflictStemExt false base
  if byteLen stem + byteLen tag + byteLen ext ≤ limit then stem ++ tag ++ ext
  else if ext != [] && byteLen tag + byteLen ext < limit then
    let ts := truncateUTF8 stem (limit - byteLen tag - byteLen ext)
    if ts != [] then ts ++ tag ++ ext else truncateUTF8 base (limit - byteLen tag) ++ tag
  else truncateUTF8 base (limit - byteLen tag) ++ tag
def guardSelf (p tag tail base : Name) : Name :=
  if p ++ tag ++ tail == base then p.dropLast ++ tag ++ tail else p ++ tag ++ tail
def buildConflictCandidateFixed (base tag : Name) (limit : Nat) : Name :=
  let (stem, ext) := splitConflictStemExt true base
  if byteLen stem + byteLen tag + byteLen ext ≤ limit then stem ++ tag ++ ext
  else
    let fb := guardSelf (truncateUTF8 base (limit - byteLen tag)) tag [] base
    if ext != [] && byteLen tag + byteLen ext < limit then
      let ts := truncateUTF8 stem (limit - byteLen tag - byteLen ext)
      if ts != [] then guardSelf ts tag ext base else fb
    else fb
def resolveConflictFixed (base : Name) (attempt limit : Nat) : Option Name :=
  let tag := conflictTag attempt
  if attempt == 0 || limit ≤ byteLen tag then none else some (buildConflictCandidateFixed base tag limit)
def validatePartSuffixOldWin (suf : Name) : Bool :=
  suf != [] && byteLen suf < maxComponentBytes - 16 && validWindowsBool maxComponentBytes ('a' :: suf)

/-! ## 3. Pre-Fix Falsification Witnesses (`BUG-1A/B/C`, `BUG-2`) -/

theorem bug1a_resolveConflict_self_collision_noext :
    let base : Name := "aaaaaaaaaaaa (1)".toList; byteLen base = 16 ∧ buildConflictCandidateOld base (conflictTag 1) 16 = base := by decide
theorem bug1b_resolveConflict_self_collision_with_ext :
    let base : Name := "aaaaaaaa (1).txt".toList; byteLen base = 16 ∧ buildConflictCandidateOld base (conflictTag 1) 16 = base := by decide
theorem bug1c_resolveConflict_cross_attempt_collision :
    let base : Name := "a (1).bb (10000)".toList
    byteLen base = 16 ∧ buildConflictCandidateOld base (conflictTag 1) 16 = base ∧
    buildConflictCandidateOld base (conflictTag 10000) 16 = base ∧
    buildConflictCandidateOld base (conflictTag 1) 16 = buildConflictCandidateOld base (conflictTag 10000) 16 := by decide
theorem bug2_partSuffix_single_probe_breaks_windows_closure :
    let suf : Name := "1.part".toList; let base : Name := "COM".toList
    validatePartSuffixOldWin suf = true ∧ validWindowsBool (maxComponentBytes - byteLen suf) base = true ∧
    isWinReservedName (base ++ suf) = true ∧ validWindowsBool maxComponentBytes (base ++ suf) = false := by decide

/-! ## 4. Conflict Tag Disjointness & Structural Lemmas -/

private def parseDigits (acc : Nat) : Name → Nat | [] => acc | c :: cs => parseDigits (acc * 10 + (c.toNat - 48)) cs
private theorem digitChar_props {d : Nat} (hd : d < 10) : (digitChar d).toNat = 48 + d ∧ digitChar d ∈ "0123456789".toList := by
  have h : d = 0 ∨ d = 1 ∨ d = 2 ∨ d = 3 ∨ d = 4 ∨ d = 5 ∨ d = 6 ∨ d = 7 ∨ d = 8 ∨ d = 9 := by omega
  rcases h with rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl <;> decide

private theorem natDigitsAux_spec (fuel n : Nat) (acc : Name) (hf : n < fuel)
    (hacc : ∀ c ∈ acc, c ∈ "0123456789".toList) :
    parseDigits 0 (natDigitsAux fuel n acc) = parseDigits n acc ∧ ∀ c ∈ natDigitsAux fuel n acc, c ∈ "0123456789".toList := by
  induction fuel generalizing n acc with
  | zero => omega
  | succ k ih =>
    rcases digitChar_props (Nat.mod_lt n (by omega)) with ⟨hd, hdm⟩
    have hacc' : ∀ c ∈ digitChar (n % 10) :: acc, c ∈ "0123456789".toList := fun c hm => by
      rcases List.mem_cons.mp hm with rfl | h2; exact hdm; exact hacc c h2
    have hstep : natDigitsAux (k + 1) n acc =
        if n / 10 = 0 then digitChar (n % 10) :: acc else natDigitsAux k (n / 10) (digitChar (n % 10) :: acc) := rfl
    rw [hstep]
    by_cases hq : n / 10 = 0
    · simp only [hq, ↓reduceIte]; exact ⟨by rw [show parseDigits 0 (digitChar (n % 10) :: acc) = parseDigits (0 * 10 + ((digitChar (n % 10)).toNat - 48)) acc from rfl, hd, show 0 * 10 + (48 + n % 10 - 48) = n by omega], hacc'⟩
    · simp only [hq, ↓reduceIte]; rcases ih (n / 10) (digitChar (n % 10) :: acc) (by omega) hacc' with ⟨hp, hm⟩
      exact ⟨by rw [hp, show parseDigits (n / 10) (digitChar (n % 10) :: acc) = parseDigits ((n / 10) * 10 + ((digitChar (n % 10)).toNat - 48)) acc from rfl, hd, show n / 10 * 10 + (48 + n % 10 - 48) = n by omega], hm⟩

private theorem getLast?_append_cons (a : Name) (x : Char) (b : Name) : (a ++ x :: b).getLast? = (x :: b).getLast? := by
  induction a with | nil => rfl | cons _ ys ih => cases h : ys ++ x :: b with | nil => cases ys <;> simp at h | cons _ _ => simpa [List.cons_append, h] using ih
private theorem getLast?_append_ne {a b : Name} (hb : b ≠ []) : (a ++ b).getLast? = b.getLast? := by
  cases b with | nil => exact absurd rfl hb | cons x xs => exact getLast?_append_cons a x xs
private theorem takeWhile_append_stop {p : Char → Bool} {a b : Name} {x : Char} (ha : ∀ c ∈ a, p c = true) (hx : p x = false) :
    (a ++ x :: b).takeWhile p = a := by
  induction a with | nil => simp [hx] | cons y _ ih => simp only [List.cons_append, List.takeWhile, ha y List.mem_cons_self]; exact congrArg (y :: ·) (ih fun c hc => ha c (List.mem_cons_of_mem y hc))
private theorem takeWhile_self_of_all {p : Char → Bool} {s : Name} (h : ∀ c ∈ s, p c = true) : s.takeWhile p = s := by
  induction s with | nil => rfl | cons x _ ih => simp only [List.takeWhile, h x List.mem_cons_self]; exact congrArg (x :: ·) (ih fun c hc => h c (List.mem_cons_of_mem x hc))

/-- Positive conflict tags are mutually suffix-disjoint across all `a1, a2 : Nat`. -/
theorem conflictTag_suffix_disjoint (p1 p2 : Name) (a1 a2 : Nat)
    (h : p1 ++ conflictTag a1 = p2 ++ conflictTag a2) : a1 = a2 := by
  unfold conflictTag at h
  have h1 : (p1 ++ [' ', '('] ++ natDigits a1) ++ [')'] = (p2 ++ [' ', '('] ++ natDigits a2) ++ [')'] := by simpa [List.append_assoc] using h
  have hrev : (natDigits a1).reverse ++ '(' :: (' ' :: p1.reverse) = (natDigits a2).reverse ++ '(' :: (' ' :: p2.reverse) := by
    simpa [List.reverse_append, List.append_assoc] using congrArg List.reverse (List.append_cancel_right h1)
  have hnd : ∀ n, ∀ c ∈ (natDigits n).reverse, (c != '(') = true := fun n c hc =>
    (by decide : ∀ x ∈ "0123456789".toList, (x != '(') = true) c ((natDigitsAux_spec (n + 1) n [] (by omega) (by simp)).2 c (List.mem_reverse.mp hc))
  have htw := congrArg (List.takeWhile (· != '(')) hrev
  rw [takeWhile_append_stop (hnd a1) (by decide), takeWhile_append_stop (hnd a2) (by decide)] at htw
  have ha : parseDigits 0 (natDigits a1) = a1 := (natDigitsAux_spec (a1 + 1) a1 [] (by omega) (by simp)).1
  have hb : parseDigits 0 (natDigits a2) = a2 := (natDigitsAux_spec (a2 + 1) a2 [] (by omega) (by simp)).1
  rw [← ha, List.reverse_inj.mp htw, hb]

private theorem conflictTag_props (a : Nat) :
    3 ≤ (conflictTag a).length ∧ (conflictTag a).getLast? = some ')' ∧
    ∀ c ∈ conflictTag a, c ≠ '.' ∧ c ≠ '/' ∧ c.toNat ≠ 0 ∧ isWinControlByte c = false ∧ isWinForbidden c = false := by
  refine ⟨by unfold conflictTag; simp, by unfold conflictTag; rw [getLast?_append_cons]; rfl, fun c hc => ?_⟩
  unfold conflictTag at hc; rcases List.mem_append.mp hc with h1 | h2
  · rcases List.mem_append.mp h1 with hsp | hdig
    · exact (by decide : ∀ x ∈ [' ', '('], x ≠ '.' ∧ x ≠ '/' ∧ x.toNat ≠ 0 ∧ isWinControlByte x = false ∧ isWinForbidden x = false) c hsp
    · exact (by decide : ∀ x ∈ "0123456789".toList, x ≠ '.' ∧ x ≠ '/' ∧ x.toNat ≠ 0 ∧ isWinControlByte x = false ∧ isWinForbidden x = false) c
        ((natDigitsAux_spec (a + 1) a [] (by omega) (by simp)).2 c hdig)
  · rcases List.mem_singleton.mp h2 with rfl; decide

private theorem truncateUTF8_spec (s : Name) (b : Nat) : (∃ r, truncateUTF8 s b ++ r = s) ∧ byteLen (truncateUTF8 s b) ≤ b := by
  induction s generalizing b with
  | nil => exact ⟨⟨[], rfl⟩, by simp [truncateUTF8, byteLen]⟩
  | cons c cs ih =>
    unfold truncateUTF8; split
    · rcases ih (b - utf8ByteLen c) with ⟨⟨r, hr⟩, _⟩; exact ⟨⟨r, by simp [hr]⟩, by simp only [byteLen]; omega⟩
    · exact ⟨⟨c :: cs, rfl⟩, by simp [byteLen]⟩

private theorem dropLast_spec (s : Name) : (∃ r, s.dropLast ++ r = s) ∧ byteLen s.dropLast ≤ byteLen s := by
  have hp : ∃ r, s.dropLast ++ r = s := by
    induction s with | nil => exact ⟨[], rfl⟩ | cons x xs ih => cases xs with | nil => exact ⟨[x], rfl⟩ | cons _ _ => rcases ih with ⟨r, hr⟩; exact ⟨r, by simp [List.dropLast, hr]⟩
  rcases hp with ⟨r, hr⟩; have h := byteLen_append s.dropLast r; rw [hr] at h; exact ⟨⟨r, hr⟩, by omega⟩

private theorem guardSelf_spec (p tag tail base : Name) (limit : Nat)
    (hbl : byteLen p + byteLen tag + byteLen tail ≤ limit) (hne : p ++ tag ++ tail = base → p ≠ []) :
    guardSelf p tag tail base ≠ base ∧ byteLen (guardSelf p tag tail base) ≤ limit ∧
    (guardSelf p tag tail base = p ++ tag ++ tail ∨ guardSelf p tag tail base = p.dropLast ++ tag ++ tail) := by
  by_cases heq : p ++ tag ++ tail = base
  · have hp := hne heq; have hge : guardSelf p tag tail base = p.dropLast ++ tag ++ tail := by simp only [guardSelf, heq, beq_self_eq_true, ↓reduceIte]
    have hplen : 1 ≤ p.length := by cases p with | nil => exact absurd rfl hp | cons _ _ => simp
    refine ⟨?_, by rw [hge, byteLen_append, byteLen_append]; have := (dropLast_spec p).2; omega, Or.inr hge⟩
    rw [hge]; intro hsame; rw [← heq] at hsame; have hlen := congrArg List.length hsame; simp only [List.length_append, List.length_dropLast] at hlen; omega
  · have hge : guardSelf p tag tail base = p ++ tag ++ tail := by simp only [guardSelf, beq_eq_false_iff_ne.mpr heq, Bool.false_eq_true, ↓reduceIte]
    exact ⟨by rw [hge]; exact heq, by rw [hge, byteLen_append, byteLen_append]; omega, Or.inl hge⟩

private theorem lastDotIdx_go_dot (s : Name) (idx : Nat) (best : Option Nat) (dot : Nat)
    (h : lastDotIdx.go idx best s = some dot) : best = some dot ∨ (idx ≤ dot ∧ s[dot - idx]? = some '.') := by
  induction s generalizing idx best with
  | nil => exact Or.inl h
  | cons c _ ih =>
    unfold lastDotIdx.go at h; rcases ih (idx + 1) (if c == '.' then some idx else best) h with h1 | ⟨_, hget⟩
    · split at h1; (rename_i hd; simp only [Option.some.injEq] at h1; subst h1; exact Or.inr ⟨Nat.le_refl _, by simp [beq_iff_eq.mp hd]⟩); exact Or.inl h1
    · refine Or.inr ⟨by omega, ?_⟩; rw [show dot - idx = (dot - (idx + 1)) + 1 by omega]; simpa using hget

private theorem splitConflictStemExt_spec (base : Name) :
    (splitConflictStemExt true base).1 ++ (splitConflictStemExt true base).2 = base ∧
    ((splitConflictStemExt true base).2 = [] ∨
     ∃ rest, (splitConflictStemExt true base).2 = '.' :: rest ∧ (splitConflictStemExt true base).2.getLast? = base.getLast? ∧
       (splitConflictStemExt true base).2.getLast? ≠ some ')' ∧ ∀ c ∈ (splitConflictStemExt true base).2, c ∈ base) := by
  unfold splitConflictStemExt
  cases hdot : lastDotIdx base with
  | none => exact ⟨by simp, Or.inl rfl⟩
  | some dot =>
    simp only; split
    · rename_i hc; simp only [Bool.and_eq_true, decide_eq_true_eq, Bool.not_true, Bool.false_or, bne_iff_ne] at hc
      have hget : base[dot]? = some '.' := by rcases lastDotIdx_go_dot base 0 none dot hdot with h0 | ⟨_, hg⟩; cases h0; simpa using hg
      have hhead : (base.drop dot).head? = some '.' := by rw [List.head?_drop]; exact hget
      cases hdrop : base.drop dot with
      | nil => simp [hdrop] at hhead
      | cons _ tl =>
        simp only [hdrop, List.head?_cons, Option.some.injEq] at hhead; subst hhead
        have hsp : base.take dot ++ ('.' :: tl) = base := by rw [← hdrop]; exact List.take_append_drop dot base
        have hgl : ('.' :: tl).getLast? = base.getLast? := by rw [← hsp, getLast?_append_cons]
        exact ⟨hsp, Or.inr ⟨tl, rfl, hgl, by rw [hgl]; exact hc.2, fun c hm => by rw [← hdrop] at hm; exact List.mem_of_mem_drop hm⟩⟩
    · exact ⟨by simp, Or.inl rfl⟩

private theorem takeWhile_ne_dot_append_of_mem {p r : Name} (hdot : '.' ∈ p) : (p ++ r).takeWhile (· != '.') = p.takeWhile (· != '.') := by
  induction p with | nil => simp at hdot | cons x _ ih => rcases List.mem_cons.mp hdot with rfl | hxs; simp [List.takeWhile]; simp only [List.cons_append, List.takeWhile]; cases (x != '.') <;> simp [ih hxs]
private theorem takeWhile_append_dot (a rest : Name) : (a ++ '.' :: rest).takeWhile (· != '.') = a.takeWhile (· != '.') := by
  induction a with | nil => simp [List.takeWhile] | cons x _ ih => simp only [List.cons_append, List.takeWhile]; cases (x != '.') <;> simp [ih]

private theorem isWinReservedName_of_last_rparen {s : Name} (hl : s.getLast? = some ')') (hnd : '.' ∉ s) : isWinReservedName s = false := by
  have htw : s.takeWhile (· != '.') = s := takeWhile_self_of_all (fun c hc => by simp [show c ≠ '.' from fun h => hnd (h ▸ hc)])
  have htr : (trimRight (· == ' ') s).getLast? = some ')' := by
    unfold trimRight; have hrev : s.reverse.head? = some ')' := by rw [List.head?_reverse]; exact hl
    cases hr : s.reverse with | nil => simp [hr] at hrev | cons _ _ => simp only [hr, List.head?_cons, Option.some.injEq] at hrev; subst hrev; simp [List.dropWhile, show (')' == ' ') = false by decide]
  have hfl : ((trimRight (· == ' ') s).map toASCIIUpper).getLast? = some ')' := by rw [List.getLast?_map, htr]; decide
  unfold isWinReservedName; rw [htw]; dsimp only; generalize (trimRight (· == ' ') s).map toASCIIUpper = folded at hfl ⊢
  have hne : ∀ t : Name, t.getLast? ≠ some ')' → (folded == t) = false := fun t ht => beq_eq_false_iff_ne.mpr (fun heq => ht (heq ▸ hfl))
  simp only [hne _ (by decide : ("CON".toList).getLast? ≠ some ')'), hne _ (by decide : ("PRN".toList).getLast? ≠ some ')'),
    hne _ (by decide : ("AUX".toList).getLast? ≠ some ')'), hne _ (by decide : ("NUL".toList).getLast? ≠ some ')'),
    hne _ (by decide : ("CONIN$".toList).getLast? ≠ some ')'), hne _ (by decide : ("CONOUT$".toList).getLast? ≠ some ')'), Bool.or_false, Bool.false_eq_true, ↓reduceIte]
  cases folded with | nil => rfl | cons _ l1 => cases l1 with | nil => rfl | cons _ l2 => cases l2 with | nil => rfl | cons _ l3 =>
    cases l3 with | nil => rfl | cons _ l4 => cases l4 with
      | nil => simp only [List.getLast?_cons_cons, List.getLast?_singleton, Option.some.injEq] at hfl; subst hfl; simp
      | cons _ _ => rfl

/-! ## 5. Universal Post-Fix Theorems (`∀ limit`, covering 255/250/16) -/

private theorem buildConflictCandidateFixed_shape (base : Name) (attempt limit : Nat)
    (hlim : byteLen (conflictTag attempt) < limit) :
    let tag := conflictTag attempt; let ext := (splitConflictStemExt true base).2; let cand := buildConflictCandidateFixed base tag limit
    cand ≠ base ∧ byteLen cand ≤ limit ∧ (∃ p r, base = p ++ r ∧
      (cand = p ++ tag ∨ (cand = p ++ tag ++ ext ∧ ∃ rest, ext = '.' :: rest ∧ ext.getLast? = base.getLast? ∧ ext.getLast? ≠ some ')' ∧ ∀ c ∈ ext, c ∈ base))) := by
  rcases splitConflictStemExt_spec base with ⟨hjoin, hext_spec⟩
  have hsp1 : utf8ByteLen ' ' = 1 := by decide
  have htag_pos : 1 ≤ byteLen (conflictTag attempt) := by
    have hcons : conflictTag attempt = ' ' :: ('(' :: natDigits attempt ++ [')']) := by simp [conflictTag]
    rw [hcons]; simp only [byteLen, hsp1]; omega
  have hfb :
      let fb := guardSelf (truncateUTF8 base (limit - byteLen (conflictTag attempt))) (conflictTag attempt) [] base
      fb ≠ base ∧ byteLen fb ≤ limit ∧ ∃ p r, base = p ++ r ∧ fb = p ++ conflictTag attempt := by
    rcases truncateUTF8_spec base (limit - byteLen (conflictTag attempt)) with ⟨⟨r0, hr0⟩, hbl0⟩
    have hgs := guardSelf_spec (truncateUTF8 base (limit - byteLen (conflictTag attempt))) (conflictTag attempt) [] base limit
      (by simp only [byteLen, Nat.add_zero]; omega) (fun heq hnil => by
        rw [hnil, List.nil_append, List.append_nil] at heq; have hle : utf8ByteLen ' ' ≤ limit - byteLen (conflictTag attempt) := by omega
        have hbase_sp : base = ' ' :: ('(' :: natDigits attempt ++ [')']) := by rw [← heq]; simp [conflictTag]
        have hne : truncateUTF8 base (limit - byteLen (conflictTag attempt)) ≠ [] := by rw [hbase_sp]; unfold truncateUTF8; simp [hle]
        exact hne hnil)
    refine ⟨hgs.1, hgs.2.1, ?_⟩
    rcases hgs.2.2 with h1 | h1
    · exact ⟨_, r0, hr0.symm, by simpa using h1⟩
    · rcases (dropLast_spec (truncateUTF8 base (limit - byteLen (conflictTag attempt)))).1 with ⟨r1, hr1⟩
      exact ⟨_, r1 ++ r0, Eq.symm (by rw [← List.append_assoc, hr1, hr0]), by simpa using h1⟩
  unfold buildConflictCandidateFixed; dsimp only; split
  · rename_i hfit
    refine ⟨fun heq => by have h1 := congrArg byteLen heq; have h2 := congrArg byteLen hjoin; rw [byteLen_append, byteLen_append] at h1; rw [byteLen_append] at h2; omega,
      by rw [byteLen_append, byteLen_append]; exact hfit, (splitConflictStemExt true base).1, (splitConflictStemExt true base).2, hjoin.symm, ?_⟩
    rcases hext_spec with hnil | hinfo; left; simp [hnil]; exact Or.inr ⟨rfl, hinfo⟩
  · split
    · rename_i _ hex; simp only [Bool.and_eq_true, bne_iff_ne, decide_eq_true_eq] at hex
      rcases hext_spec with hnil | hinfo; exact absurd hnil hex.1
      split
      · rename_i hts_ne
        have hts_ne' : truncateUTF8 (splitConflictStemExt true base).1 (limit - byteLen (conflictTag attempt) - byteLen (splitConflictStemExt true base).2) ≠ [] := by simpa using hts_ne
        rcases truncateUTF8_spec (splitConflictStemExt true base).1 (limit - byteLen (conflictTag attempt) - byteLen (splitConflictStemExt true base).2) with ⟨⟨r0, hr0⟩, hbl0⟩
        have hgs := guardSelf_spec _ (conflictTag attempt) (splitConflictStemExt true base).2 base limit (by omega) (fun _ => hts_ne')
        refine ⟨hgs.1, hgs.2.1, ?_⟩
        rcases hgs.2.2 with h1 | h1
        · exact ⟨_, r0 ++ (splitConflictStemExt true base).2, Eq.symm (by rw [← List.append_assoc, hr0, hjoin]), Or.inr ⟨h1, hinfo⟩⟩
        · rcases (dropLast_spec (truncateUTF8 (splitConflictStemExt true base).1 (limit - byteLen (conflictTag attempt) - byteLen (splitConflictStemExt true base).2))).1 with ⟨r1, hr1⟩
          exact ⟨_, (r1 ++ r0) ++ (splitConflictStemExt true base).2, Eq.symm (by rw [← List.append_assoc, ← List.append_assoc, hr1, hr0, hjoin]), Or.inr ⟨h1, hinfo⟩⟩
      · rcases hfb with ⟨h1, h2, p, r, hp, hc⟩; exact ⟨h1, h2, p, r, hp, Or.inl hc⟩
    · rcases hfb with ⟨h1, h2, p, r, hp, hc⟩; exact ⟨h1, h2, p, r, hp, Or.inl hc⟩

/-- Universal non-self-collision (`∀ base attempt limit`): `resolveConflictFixed` never returns `base`. -/
theorem resolveConflictFixed_ne_base (base : Name) (attempt limit : Nat) {cand : Name}
    (h : resolveConflictFixed base attempt limit = some cand) : cand ≠ base := by
  unfold resolveConflictFixed at h; dsimp only at h; split at h; cases h
  rename_i hok; simp only [Bool.or_eq_true, beq_iff_eq, decide_eq_true_eq, not_or] at hok; simp only [Option.some.injEq] at h; rw [← h]
  exact (buildConflictCandidateFixed_shape base attempt limit (by omega)).1

/-- Universal cross-attempt injectivity (`∀ base limit a1 a2`): distinct attempts produce distinct names. -/
theorem resolveConflictFixed_injective (base : Name) (limit a1 a2 : Nat) {c1 c2 : Name}
    (h1 : resolveConflictFixed base a1 limit = some c1) (h2 : resolveConflictFixed base a2 limit = some c2) (heq : c1 = c2) : a1 = a2 := by
  unfold resolveConflictFixed at h1 h2; dsimp only at h1 h2; split at h1; cases h1; split at h2; cases h2
  rename_i hok1 hok2; simp only [Bool.or_eq_true, beq_iff_eq, decide_eq_true_eq, not_or] at hok1 hok2; simp only [Option.some.injEq] at h1 h2
  rcases (buildConflictCandidateFixed_shape base a1 limit (by omega)).2.2 with ⟨p1, _, _, hs1⟩
  rcases (buildConflictCandidateFixed_shape base a2 limit (by omega)).2.2 with ⟨p2, _, _, hs2⟩
  rw [h1] at hs1; rw [h2] at hs2
  have ht1_ne : conflictTag a1 ≠ [] := fun hn => by have := (conflictTag_props a1).1; simp [hn] at this
  have ht2_ne : conflictTag a2 ≠ [] := fun hn => by have := (conflictTag_props a2).1; simp [hn] at this
  rcases hs1 with hc1 | ⟨hc1, r1, hr1, _, hne1, _⟩ <;> rcases hs2 with hc2 | ⟨hc2, r2, hr2, _, hne2, _⟩
  · rw [hc1, hc2] at heq; exact conflictTag_suffix_disjoint p1 p2 a1 a2 heq
  · exfalso; have hl1 : c1.getLast? = some ')' := by rw [hc1, getLast?_append_ne ht1_ne]; exact (conflictTag_props a1).2.1
    have hl2 : c2.getLast? = (splitConflictStemExt true base).2.getLast? := by rw [hc2, hr2, getLast?_append_cons]
    rw [heq, hl2] at hl1; exact hne2 hl1
  · exfalso; have hl2 : c2.getLast? = some ')' := by rw [hc2, getLast?_append_ne ht2_ne]; exact (conflictTag_props a2).2.1
    have hl1 : c1.getLast? = (splitConflictStemExt true base).2.getLast? := by rw [hc1, hr1, getLast?_append_cons]
    rw [← heq, hl1] at hl2; exact hne1 hl2
  · rw [hc1, hc2] at heq; exact conflictTag_suffix_disjoint p1 p2 a1 a2 (List.append_cancel_right heq)

/-- Universal budget & validity closure (`∀ base attempt limit`): stays within `limit` and preserves POSIX & Windows validity. -/
theorem resolveConflictFixed_budget_and_valid (base : Name) (attempt limit maxB : Nat) {cand : Name}
    (h : resolveConflictFixed base attempt limit = some cand) :
    byteLen cand ≤ limit ∧ (ValidPOSIX maxB base → ValidPOSIX limit cand) ∧ (ValidWindows maxB base → ValidWindows limit cand) := by
  unfold resolveConflictFixed at h; dsimp only at h; split at h; cases h
  rename_i hok; simp only [Bool.or_eq_true, beq_iff_eq, decide_eq_true_eq, not_or] at hok; simp only [Option.some.injEq] at h
  rcases buildConflictCandidateFixed_shape base attempt limit (by omega) with ⟨_, hbl, p, r, hbase, hshape⟩
  rw [h] at hbl hshape; have ht_props := conflictTag_props attempt
  have ht_ne : conflictTag attempt ≠ [] := fun hn => by have := ht_props.1; simp [hn] at this
  have hmem : ∀ c ∈ cand, c ∈ base ∨ c ∈ conflictTag attempt := fun c hc => by
    rcases hshape with h1 | ⟨h1, _, _, _, _, hext⟩
    · rw [h1] at hc; rcases List.mem_append.mp hc with hp | ht; exact Or.inl (hbase ▸ List.mem_append_left r hp); exact Or.inr ht
    · rw [h1] at hc; rcases List.mem_append.mp hc with hpt | he
      · rcases List.mem_append.mp hpt with hp | ht; exact Or.inl (hbase ▸ List.mem_append_left r hp); exact Or.inr ht
      · exact Or.inl (hext c he)
  have hlen3 : 3 ≤ cand.length := by have := ht_props.1; rcases hshape with h1 | ⟨h1, _⟩ <;> (rw [h1]; simp only [List.length_append]; omega)
  have hposix : ValidPOSIX maxB base → ValidPOSIX limit cand := fun hv =>
    ⟨fun hn => by simp [hn] at hlen3, fun hn => by simp [hn] at hlen3, fun hn => by simp [hn] at hlen3,
     fun c hc => by rcases hmem c hc with hb | ht; exact hv.2.2.2.1 c hb; exact ⟨(ht_props.2.2 c ht).2.1, (ht_props.2.2 c ht).2.2.1⟩, hbl⟩
  refine ⟨hbl, hposix, fun hw => ⟨hposix hw.1, fun c hc => ?_, ?_, ?_⟩⟩
  · rcases hmem c hc with hb | ht; exact hw.2.1 c hb; exact ⟨(ht_props.2.2 c ht).2.2.2.1, (ht_props.2.2 c ht).2.2.2.2⟩
  · intro c hl; rcases hshape with h1 | ⟨h1, rest, hrest, hgl, _, _⟩
    · rw [h1, getLast?_append_ne ht_ne, ht_props.2.1, Option.some.injEq] at hl; subst hl; decide
    · rw [h1, hrest, getLast?_append_cons, ← hrest, hgl] at hl; exact hw.2.2.1 c hl
  · by_cases hdot : '.' ∈ p
    · have htw : cand.takeWhile (· != '.') = base.takeWhile (· != '.') := by
        rcases hshape with h1 | ⟨h1, _⟩
        · rw [h1, hbase, takeWhile_ne_dot_append_of_mem hdot, takeWhile_ne_dot_append_of_mem hdot]
        · rw [h1, List.append_assoc, hbase, takeWhile_ne_dot_append_of_mem hdot, takeWhile_ne_dot_append_of_mem hdot]
      unfold isWinReservedName; rw [htw]; exact hw.2.2.2
    · have hnd_pt : '.' ∉ (p ++ conflictTag attempt) := fun hm => by rcases List.mem_append.mp hm with hp | ht; exact hdot hp; exact (ht_props.2.2 '.' ht).1 rfl
      have hl_pt : (p ++ conflictTag attempt).getLast? = some ')' := by rw [getLast?_append_ne ht_ne]; exact ht_props.2.1
      rcases hshape with h1 | ⟨h1, rest, hrest, _, _, _⟩
      · rw [h1]; exact isWinReservedName_of_last_rparen hl_pt hnd_pt
      · rw [h1, hrest]; unfold isWinReservedName; rw [takeWhile_append_dot]; exact isWinReservedName_of_last_rparen hl_pt hnd_pt

/-- Universal BUG-2 closure (`∀ limit rest base`): dot-prefixed `PartSuffix` preserves `ValidWindows limit`. -/
theorem fix2_dot_prefixed_suffix_windows_universal_closure (limit : Nat) (rest base : Name)
    (hsuf : ValidWindows limit ('a' :: '.' :: rest)) (hbase : ValidWindows (limit - byteLen ('.' :: rest)) base) :
    ValidWindows limit (base ++ '.' :: rest) := by
  have hrest_ne : rest ≠ [] := fun hnil => by subst hnil; exact (hsuf.2.2.1 '.' rfl).1 rfl
  have htot_len : 3 ≤ (base ++ '.' :: rest).length := by
    have hb : 1 ≤ base.length := by cases base with | nil => exact absurd rfl hbase.1.1 | cons _ _ => simp
    have hr : 1 ≤ rest.length := by cases rest with | nil => exact absurd rfl hrest_ne | cons _ _ => simp
    simp only [List.length_append, List.length_cons]; omega
  have hbl : byteLen (base ++ '.' :: rest) ≤ limit := by rw [byteLen_append]; have h1 : utf8ByteLen 'a' + byteLen ('.' :: rest) ≤ limit := hsuf.1.2.2.2.2; have h2 := hbase.1.2.2.2.2; omega
  have hch : ∀ c ∈ (base ++ '.' :: rest), c ≠ '/' ∧ c.toNat ≠ 0 ∧ isWinControlByte c = false ∧ isWinForbidden c = false := fun c hc => by
    rcases List.mem_append.mp hc with hb | hs
    · exact ⟨(hbase.1.2.2.2.1 c hb).1, (hbase.1.2.2.2.1 c hb).2, (hbase.2.1 c hb).1, (hbase.2.1 c hb).2⟩
    · have hm : c ∈ ('a' :: '.' :: rest) := List.mem_cons_of_mem 'a' hs
      exact ⟨(hsuf.1.2.2.2.1 c hm).1, (hsuf.1.2.2.2.1 c hm).2, (hsuf.2.1 c hm).1, (hsuf.2.1 c hm).2⟩
  refine ⟨⟨fun h => by simp [h] at htot_len, fun h => by simp [h] at htot_len, fun h => by simp [h] at htot_len,
    fun c hc => ⟨(hch c hc).1, (hch c hc).2.1⟩, hbl⟩, fun c hc => ⟨(hch c hc).2.2.1, (hch c hc).2.2.2⟩,
    fun c hl => by rw [getLast?_append_cons] at hl; exact hsuf.2.2.1 c (by rw [show ('a' :: '.' :: rest) = ['a'] ++ ('.' :: rest) from rfl, getLast?_append_cons]; exact hl),
    by unfold isWinReservedName; rw [takeWhile_append_dot]; exact hbase.2.2.2⟩

#print axioms utf16_le_utf8_universal
#print axioms bug1a_resolveConflict_self_collision_noext
#print axioms bug1b_resolveConflict_self_collision_with_ext
#print axioms bug1c_resolveConflict_cross_attempt_collision
#print axioms bug2_partSuffix_single_probe_breaks_windows_closure
#print axioms conflictTag_suffix_disjoint
#print axioms resolveConflictFixed_ne_base
#print axioms resolveConflictFixed_injective
#print axioms resolveConflictFixed_budget_and_valid
#print axioms fix2_dot_prefixed_suffix_windows_universal_closure

end PathAlgConflict
