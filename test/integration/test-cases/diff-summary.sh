diff_summary_input_dir="${cases_dir}/diff-summary/input"
diff_summary_tmp=$(mktemp -d)
diff_summary_out=${diff_summary_tmp}/summary.out
diff_summary_err=${diff_summary_tmp}/summary.err

case_title="diff summary"

# diff_summary_run runs `helmfile diff --summary --suppress-diff` with the given
# extra arguments and stores its exit code in diff_summary_code.
function diff_summary_run() {
    diff_summary_code=0
    ${helmfile} -f ${diff_summary_input_dir}/helmfile.yaml diff --summary --suppress-diff "$@" \
        1> ${diff_summary_out} 2> ${diff_summary_err} || diff_summary_code=$?
    info "helmfile diff --summary $* exited with ${diff_summary_code}:"
    cat ${diff_summary_out}
}

# diff_summary_assert_row checks the row of a release: its namespace, its
# installed chart version (empty when not installed) and its action. The
# columns are separated by a tab and padded with spaces.
function diff_summary_assert_row() {
    local name=$1 installed=$2 action=$3 sep='[[:space:]]+'
    local re="^${name}${sep}${test_ns}${sep}[^[:space:]]+${sep}${installed:+${installed}${sep}}${action}\$"
    grep -qE "${re}" ${diff_summary_out} || {
        cat ${diff_summary_err}
        fail "expected the row of ${name} to match \"${re}\""
    }
}

test_start "$case_title"

info "Installing the initial releases"
${helmfile} -f ${diff_summary_input_dir}/initial.yaml apply || fail "\"helmfile apply\" of the initial releases shouldn't fail"

info "Summarizing the changes, without the release that fails"
diff_summary_run --detailed-exitcode --selector name!=diff-summary-broken
[ "${diff_summary_code}" = "2" ] || fail "\"helmfile diff --summary --detailed-exitcode\" should exit 2 when releases change, got ${diff_summary_code}"
head -n 1 ${diff_summary_out} | grep -qE '^NAME[[:space:]]+NAMESPACE[[:space:]]+CHART[[:space:]]+VERSION[[:space:]]+INSTALLED[[:space:]]+ACTION$' || fail "the summary should start with its header"
diff_summary_assert_row diff-summary-deleted 0.1.0 delete
diff_summary_assert_row diff-summary-new "" install
diff_summary_assert_row diff-summary-unchanged 0.1.0 "no change"
diff_summary_assert_row diff-summary-upgraded 0.1.0 upgrade
[ "$(wc -l < ${diff_summary_out})" -eq 5 ] || fail "the summary should have a header and 4 rows"

info "Summarizing the changes, with the release that fails"
diff_summary_run --detailed-exitcode
[ "${diff_summary_code}" = "1" ] || fail "\"helmfile diff --summary\" should exit 1 when a release fails, got ${diff_summary_code}"
diff_summary_assert_row diff-summary-broken "" error
diff_summary_assert_row diff-summary-new "" install
diff_summary_assert_row diff-summary-upgraded 0.1.0 upgrade
grep -q "values-file-that-does-not-exist.yaml" ${diff_summary_err} || fail "the error of the failing release should be printed"

info "Applying the desired state"
${helmfile} -f ${diff_summary_input_dir}/helmfile.yaml apply --selector name!=diff-summary-broken || fail "\"helmfile apply\" shouldn't fail"

info "Summarizing once the desired state is applied"
diff_summary_run --detailed-exitcode --selector name!=diff-summary-broken
[ "${diff_summary_code}" = "0" ] || fail "\"helmfile diff --summary --detailed-exitcode\" should exit 0 when nothing changes, got ${diff_summary_code}"
diff_summary_assert_row diff-summary-deleted "" "no change"
diff_summary_assert_row diff-summary-new 0.1.0 "no change"
diff_summary_assert_row diff-summary-unchanged 0.1.0 "no change"
diff_summary_assert_row diff-summary-upgraded 0.1.0 "no change"

info "Cleaning up the diff summary releases"
${helmfile} -f ${diff_summary_input_dir}/helmfile.yaml destroy --selector name!=diff-summary-broken || fail "\"helmfile destroy\" shouldn't fail"
rm -rf ${diff_summary_tmp}

test_pass "$case_title"
