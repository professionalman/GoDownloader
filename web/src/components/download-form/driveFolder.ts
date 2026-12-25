const FOLDER_LINK =
  /^https?:\/\/drive\.google\.com\/(?:(?:[^?#]*\/)?folders\/[\w-]{10,}\/?(?:[?#]|$)|(?:[^?#]*\/)?(?:embedded)?folderview\?(?:[^#]*&)?id=[\w-]{10,})/i;

/** Whether a link leads to a folder on Google Drive. Its files are chosen first. */
export const isDriveFolder = (link: string) => FOLDER_LINK.test(link.trim());
