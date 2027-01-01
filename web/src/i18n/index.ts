// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import i18n from "i18next";
import { initReactI18next } from "react-i18next";

import actions from "./en/actions.json";
import activeshells from "./en/activeshells.json";
import addressspace from "./en/addressspace.json";
import admintokens from "./en/admintokens.json";
import aggregate from "./en/aggregate.json";
import audit from "./en/audit.json";
import auth from "./en/auth.json";
import backup from "./en/backup.json";
import bell from "./en/bell.json";
import common from "./en/common.json";
import configs from "./en/configs.json";
import containerdetail from "./en/containerdetail.json";
import containers from "./en/containers.json";
import dashboard from "./en/dashboard.json";
import env from "./en/env.json";
import envaccess from "./en/envaccess.json";
import envsettings from "./en/envsettings.json";
import events from "./en/events.json";
import fleet from "./en/fleet.json";
import fullpage from "./en/fullpage.json";
import git from "./en/git.json";
import gitsource from "./en/gitsource.json";
import grants from "./en/grants.json";
import https from "./en/https.json";
import images from "./en/images.json";
import ingresspage from "./en/ingresspage.json";
import install from "./en/install.json";
import invite from "./en/invite.json";
import janitor from "./en/janitor.json";
import janitordefaults from "./en/janitordefaults.json";
import janitorkeep from "./en/janitorkeep.json";
import janitornodes from "./en/janitornodes.json";
import janitorpolicy from "./en/janitorpolicy.json";
import janitorrun from "./en/janitorrun.json";
import janitorstatus from "./en/janitorstatus.json";
import jobs from "./en/jobs.json";
import logs from "./en/logs.json";
import needs from "./en/needs.json";
import networks from "./en/networks.json";
import noaccess from "./en/noaccess.json";
import nodes from "./en/nodes.json";
import overview from "./en/overview.json";
import owned from "./en/owned.json";
import ownself from "./en/ownself.json";
import placement from "./en/placement.json";
import poolguide from "./en/poolguide.json";
import pulls from "./en/pulls.json";
import reason from "./en/reason.json";
import registries from "./en/registries.json";
import restartloop from "./en/restartloop.json";
import restore from "./en/restore.json";
import schedule from "./en/schedule.json";
import search from "./en/search.json";
import secrets from "./en/secrets.json";
import serviceaccounts from "./en/serviceaccounts.json";
import servicedetail from "./en/servicedetail.json";
import serviceform from "./en/serviceform.json";
import services from "./en/services.json";
import sessions from "./en/sessions.json";
import settings from "./en/settings.json";
import setup from "./en/setup.json";
import shell from "./en/shell.json";
import specedit from "./en/specedit.json";
import stackacceptlive from "./en/stackacceptlive.json";
import stackadopt from "./en/stackadopt.json";
import stackadoptcheck from "./en/stackadoptcheck.json";
import stackadoptpaste from "./en/stackadoptpaste.json";
import stackchanges from "./en/stackchanges.json";
import stackconverge from "./en/stackconverge.json";
import stackdeploy from "./en/stackdeploy.json";
import stackdrift from "./en/stackdrift.json";
import stackdriftcause from "./en/stackdriftcause.json";
import stackdriftlist from "./en/stackdriftlist.json";
import stackeditor from "./en/stackeditor.json";
import stackgenerated from "./en/stackgenerated.json";
import stackgit from "./en/stackgit.json";
import stackhistory from "./en/stackhistory.json";
import stackimport from "./en/stackimport.json";
import stackingress from "./en/stackingress.json";
import stacklinks from "./en/stacklinks.json";
import stacklists from "./en/stacklists.json";
import stacklogs from "./en/stacklogs.json";
import stackoverview from "./en/stackoverview.json";
import stackownership from "./en/stackownership.json";
import stackproblems from "./en/stackproblems.json";
import stackpull from "./en/stackpull.json";
import stackremove from "./en/stackremove.json";
import stackrendered from "./en/stackrendered.json";
import stackresources from "./en/stackresources.json";
import stackrestore from "./en/stackrestore.json";
import stackretention from "./en/stackretention.json";
import stackrevertsdrift from "./en/stackrevertsdrift.json";
import stackreview from "./en/stackreview.json";
import stackrevision from "./en/stackrevision.json";
import stackrollback from "./en/stackrollback.json";
import stacks from "./en/stacks.json";
import stackstandalone from "./en/stackstandalone.json";
import stackstop from "./en/stackstop.json";
import stackunmanaged from "./en/stackunmanaged.json";
import stackunmanagedpage from "./en/stackunmanagedpage.json";
import stackupdate from "./en/stackupdate.json";
import stackvars from "./en/stackvars.json";
import stackyamldiff from "./en/stackyamldiff.json";
import stats from "./en/stats.json";
import subnetpicker from "./en/subnetpicker.json";
import switcher from "./en/switcher.json";
import tags from "./en/tags.json";
import tasks from "./en/tasks.json";
import teams from "./en/teams.json";
import terminal from "./en/terminal.json";
import tokens from "./en/tokens.json";
import updateprogress from "./en/updateprogress.json";
import updates from "./en/updates.json";
import usedby from "./en/usedby.json";
import userpage from "./en/userpage.json";
import users from "./en/users.json";
import volumes from "./en/volumes.json";
import vulns from "./en/vulns.json";
import vulnsagent from "./en/vulnsagent.json";
import vulnsgate from "./en/vulnsgate.json";
import vulnsignore from "./en/vulnsignore.json";
import vulnsmute from "./en/vulnsmute.json";
import vulnspage from "./en/vulnspage.json";
import vulnsscan from "./en/vulnsscan.json";
import vulnssettings from "./en/vulnssettings.json";

// English only for now (D-65). Resources are bundled statically, so there is
// no language detector and no backend plugin: nothing is fetched at runtime.
// Each later plan adds its own namespace file (setup, auth, shell, env,
// dashboard, audit, overview, install, reason, settings, envsettings, fullpage, switcher, aggregate, bell, backup, invite, needs, users, userpage, sessions, teams, grants, envaccess, owned, noaccess, restore, schedule, actions, activeshells, containers, containerdetail, networks, volumes, logs, terminal, events, pulls, jobs, registries, images, usedBy, tags, services, servicedetail, serviceForm, tasks, specedit, placement, nodes, secrets, configs, stats, restartLoop, addressSpace, subnetPicker, poolGuide, stacks, stackAcceptLive, stackAdopt, stackAdoptCheck, stackAdoptPaste, stackChanges, stackConverge, stackDeploy, stackDrift, stackDriftCause, stackDriftList, stackEditor, stackGenerated, stackHistory, stackImport, stackLinks, stackLists, stackLogs, stackOverview, stackOwnership, stackProblems, stackPull, stackRendered, stackResources, stackRestore, stackRetention, stackReview, stackRevertsDrift, stackRevision, stackRollback, stackStandalone, stackUnmanaged, stackUnmanagedPage, stackVars, stackYamlDiff, gitSource, stackGit, stackIngress, ingress, ingressPage, janitor, janitorDefaults, janitorKeep, janitorNodes, janitorPolicy, janitorRun, janitorStatus, search, https, tokens, serviceAccounts, adminTokens, ownSelf, updateprogress) and registers it
// here, so parallel work never edits the same JSON. The "containers" namespace
// holds the containers list copy, the "search" namespace the header search and palette copy, and the "terminal" namespace the browser shell's
// (never "shell", which is the app chrome's). Keys are shaped
// area.screen.element. Plural keys use the i18next _one and _other suffixes.
export const resources = {
  en: {
    actions,
    activeshells,
    addressSpace: addressspace,
    adminTokens: admintokens,
    aggregate,
    audit,
    auth,
    backup,
    bell,
    common,
    configs,
    containerdetail,
    containers,
    dashboard,
    env,
    envaccess,
    envsettings,
    events,
    fleet,
    fullpage,
    git,
    gitSource: gitsource,
    grants,
    https,
    images,
    // stackingress.json holds two namespaces: the stack screens read stackIngress.*, every ingress
    // object reads ingress.owned.*, so the one file is registered under both names.
    ingress: stackingress,
    ingressPage: ingresspage,
    install,
    invite,
    janitor,
    janitorDefaults: janitordefaults,
    janitorKeep: janitorkeep,
    janitorNodes: janitornodes,
    janitorPolicy: janitorpolicy,
    janitorRun: janitorrun,
    janitorStatus: janitorstatus,
    jobs,
    logs,
    needs,
    networks,
    noaccess,
    nodes,
    overview,
    owned,
    ownSelf: ownself,
    placement,
    poolGuide: poolguide,
    pulls,
    reason,
    registries,
    restartLoop: restartloop,
    restore,
    schedule,
    search,
    secrets,
    serviceAccounts: serviceaccounts,
    servicedetail,
    serviceForm: serviceform,
    services,
    sessions,
    settings,
    setup,
    shell,
    specEditor: specedit,
    stackAcceptLive: stackacceptlive,
    stackAdopt: stackadopt,
    stackAdoptCheck: stackadoptcheck,
    stackAdoptPaste: stackadoptpaste,
    stackChanges: stackchanges,
    stackConverge: stackconverge,
    stackDeploy: stackdeploy,
    stackDrift: stackdrift,
    stackDriftCause: stackdriftcause,
    stackDriftList: stackdriftlist,
    stackEditor: stackeditor,
    stackHistory: stackhistory,
    stackGenerated: stackgenerated,
    stackGit: stackgit,
    stackImport: stackimport,
    stackIngress: stackingress,
    stackLogs: stacklogs,
    stackLinks: stacklinks,
    stackLists: stacklists,
    stackOverview: stackoverview,
    stackOwnership: stackownership,
    stackProblems: stackproblems,
    stackPull: stackpull,
    stackRemove: stackremove,
    stackRendered: stackrendered,
    stackResources: stackresources,
    stackRestore: stackrestore,
    stackRetention: stackretention,
    stackStop: stackstop,
    stackUnmanaged: stackunmanaged,
    stackUnmanagedPage: stackunmanagedpage,
    stackUpdate: stackupdate,
    stackReview: stackreview,
    stackRevertsDrift: stackrevertsdrift,
    stackRevision: stackrevision,
    stackRollback: stackrollback,
    stackStandalone: stackstandalone,
    stackVars: stackvars,
    stackYamlDiff: stackyamldiff,
    stacks,
    stats,
    subnetPicker: subnetpicker,
    switcher,
    tags,
    tasks,
    teams,
    terminal,
    tokens,
    updateprogress,
    updates,
    usedBy: usedby,
    userpage,
    users,
    volumes,
    // The vulns namespace is one resource merged from area files (D-17). Each file nests its keys under
    // "vulns" and owns distinct second segments, so parallel plans never edit the same JSON.
    vulns: {
      vulns: {
        ...vulns.vulns,
        ...vulnsagent.vulns,
        ...vulnspage.vulns,
        ...vulnsscan.vulns,
        ...vulnsignore.vulns,
        ...vulnsmute.vulns,
        ...vulnssettings.vulns,
      },
    },
    vulnsGate: vulnsgate,
  },
} as const;

void i18n.use(initReactI18next).init({
  resources,
  lng: "en",
  fallbackLng: "en",
  defaultNS: "common",
  ns: Object.keys(resources.en),
  interpolation: {
    // React already escapes rendered values.
    escapeValue: false,
  },
});

export default i18n;
